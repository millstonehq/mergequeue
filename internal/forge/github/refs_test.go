package github

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

func TestRecord(t *testing.T) {
	fake := newFake(t)
	f := fake.forge(t)
	ctx := t.Context()

	data, commit, err := f.ReadRecord(ctx)
	if err != nil || data != nil || commit != "" {
		t.Fatalf("no branch: ReadRecord = %q, %q, %v", data, commit, err)
	}
	first, err := f.WriteRecord(ctx, []byte(`{"version":1}`), "", "idle (mq v1)")
	if err != nil {
		t.Fatal(err)
	}
	if c := fake.get(first); len(c.Parents) != 0 || c.Message != "idle (mq v1)" {
		t.Fatalf("first record commit %+v", c)
	}
	second, err := f.WriteRecord(ctx, []byte(`{"version":1,"phase":"building"}`), first, "build")
	if err != nil {
		t.Fatal(err)
	}
	if c := fake.get(second); !slices.Equal(c.Parents, []string{first}) {
		t.Fatalf("second record commit parents %v", c.Parents)
	}
	if entries := fake.trees[fake.get(second).Tree]; len(entries) != 1 || entries["record.json"] == "" {
		t.Fatalf("record tree %v", entries)
	}
	data, commit, err = f.ReadRecord(ctx)
	if err != nil || string(data) != `{"version":1,"phase":"building"}` || commit != second {
		t.Fatalf("ReadRecord = %q, %q, %v", data, commit, err)
	}

	// Another tick created the branch first.
	if _, err := f.WriteRecord(ctx, []byte(`{}`), "", "init"); !errors.Is(err, forge.ErrNotFastForward) {
		t.Fatalf("create over an existing branch: %v", err)
	}
	// Another tick moved the branch past first.
	if _, err := f.WriteRecord(ctx, []byte(`{}`), first, "stale"); !errors.Is(err, forge.ErrNotFastForward) {
		t.Fatalf("write from a stale parent: %v", err)
	}
	if fake.ref("heads/mq/state") != second {
		t.Fatal("a refused write moved mq/state")
	}
}

func TestContains(t *testing.T) {
	fake := newFake(t)
	f := fake.forge(t)
	ctx := t.Context()
	a := fake.commit("a", "t1")
	b := fake.commit("b", "t2", a)
	c := fake.commit("c", "t3", b)
	d := fake.commit("d", "t4", a)
	for _, tc := range []struct {
		ancestor, descendant string
		want                 bool
	}{
		{a, c, true},  // ahead
		{c, c, true},  // identical
		{c, a, false}, // behind
		{b, d, false}, // diverged
	} {
		got, err := f.Contains(ctx, tc.ancestor, tc.descendant)
		if err != nil || got != tc.want {
			t.Errorf("Contains(%s, %s) = %v, %v; want %v", fake.get(tc.ancestor).Message, fake.get(tc.descendant).Message, got, err, tc.want)
		}
	}
	if _, err := f.Contains(ctx, a, "0000000000000000000000000000000000000000"); err == nil {
		t.Error("Contains with an unknown commit returned no error")
	}
}

func TestFastForward(t *testing.T) {
	fake := newFake(t)
	base := fake.commit("base", "t0")
	head := fake.commit("batch", "t1", base)
	other := fake.commit("pushed to main", "t2", base)
	fake.setRef("heads/main", base)
	f := fake.forge(t)
	ctx := t.Context()

	if err := f.FastForward(ctx, base, head); err != nil {
		t.Fatal(err)
	}
	if fake.ref("heads/main") != head {
		t.Fatal("main did not move")
	}
	if err := f.FastForward(ctx, base, head); err != nil {
		t.Fatalf("repeating a landed fast-forward: %v", err)
	}

	// GitHub refuses the update, but main already is the head: another tick landed it.
	fake.refuseFF["heads/main"] = true
	if err := f.FastForward(ctx, base, head); err != nil {
		t.Fatalf("refused while main equals head: %v", err)
	}
	delete(fake.refuseFF, "heads/main")

	// A person pushed to main.
	fake.setRef("heads/main", other)
	if err := f.FastForward(ctx, base, head); !errors.Is(err, forge.ErrNotFastForward) {
		t.Fatalf("main moved: %v", err)
	}
	if fake.ref("heads/main") != other {
		t.Fatal("a refused fast-forward moved main")
	}
}

type batchRepo struct {
	fake    *fakeGitHub
	f       *Forge
	base    string
	members []machine.Member
	key     string
}

func newBatchRepo(t *testing.T) batchRepo {
	fake := newFake(t)
	root := fake.commit("root", "t0")
	base := fake.commit("main", "t1", root)
	fake.setRef("heads/main", base)
	one := fake.commit("one", "t2", root)
	two := fake.commit("two", "t3", base)
	fake.pulls[1] = &fakePull{Number: 1, Title: "Add one", Body: "Why one.\r\n\r\nCo-authored-by: A <a@example.com>\r\n", Head: one, Base: "main", State: "open"}
	fake.pulls[2] = &fakePull{Number: 2, Title: "Add two", Body: "", Head: two, Base: "main", State: "open"}
	members := []machine.Member{{ID: 1, Head: one}, {ID: 2, Head: two}}
	return batchRepo{fake: fake, f: fake.forge(t), base: base, members: members, key: machine.BatchKey(base, members, attempt1)}
}

func (b batchRepo) build(t *testing.T, method forge.MergeMethod) machine.Build {
	t.Helper()
	build, err := b.f.BuildBatch(t.Context(), b.key, b.base, b.members, method)
	if err != nil {
		t.Fatal(err)
	}
	return build
}

// checkBuilt checks what every build must leave: the batch branch at the head, one commit
// per member chained on base, and no scratch branch.
func (b batchRepo) checkBuilt(t *testing.T, build machine.Build) {
	t.Helper()
	if build.Conflict != 0 || len(build.Commits) != len(b.members) || build.Commits[len(build.Commits)-1] != build.Head {
		t.Fatalf("build %+v", build)
	}
	if got := b.fake.ref("heads/" + machine.BatchBranch(b.key)); got != build.Head {
		t.Fatalf("%s at %s, want %s", machine.BatchBranch(b.key), got, build.Head)
	}
	if got := b.fake.ref("heads/mq/tmp-" + b.key[:16]); got != "" {
		t.Fatal("the scratch branch was left behind")
	}
	prev := b.base
	for _, c := range build.Commits {
		if got := b.fake.get(c).Parents[0]; got != prev {
			t.Fatalf("commit %s has first parent %s, want %s", c, got, prev)
		}
		prev = c
	}
}

func TestBuildBatchSquash(t *testing.T) {
	b := newBatchRepo(t)
	build := b.build(t, forge.Squash)
	b.checkBuilt(t, build)

	first, second := b.fake.get(build.Commits[0]), b.fake.get(build.Commits[1])
	if want := "Add one (#1)\n\nWhy one.\n\nCo-authored-by: A <a@example.com>\nmq-batch: " + b.key; first.Message != want {
		t.Errorf("first message %q, want %q", first.Message, want)
	}
	if want := "Add two (#2)\n\nmq-batch: " + b.key; second.Message != want {
		t.Errorf("last message %q, want %q", second.Message, want)
	}
	if len(first.Parents) != 1 || len(second.Parents) != 1 {
		t.Errorf("squash commits have parents %v and %v", first.Parents, second.Parents)
	}
	// The tree is the one GitHub computed merging the member onto the tip.
	if first.Tree != "tree(t1+"+b.members[0].Head+")" {
		t.Errorf("first tree %s", first.Tree)
	}
	// Member 2's head is a child of base, so merging it onto the first commit is a merge.
	if second.Tree != "tree("+first.Tree+"+"+b.members[1].Head+")" {
		t.Errorf("second tree %s", second.Tree)
	}
}

func TestBuildBatchMerge(t *testing.T) {
	b := newBatchRepo(t)
	build := b.build(t, forge.Merge)
	b.checkBuilt(t, build)

	first, second := b.fake.get(build.Commits[0]), b.fake.get(build.Commits[1])
	if !slices.Equal(first.Parents, []string{b.base, b.members[0].Head}) || !slices.Equal(second.Parents, []string{build.Commits[0], b.members[1].Head}) {
		t.Errorf("merge parents %v and %v", first.Parents, second.Parents)
	}
	if first.Message != "Add one (#1)\n\nWhy one.\n\nCo-authored-by: A <a@example.com>\nmq-batch: "+b.key || second.Message != "Add two (#2)\n\nmq-batch: "+b.key {
		t.Errorf("messages %q and %q", first.Message, second.Message)
	}
}

// A squash commit that changes nothing would publish the change a second time, so the
// member is refused. Merge mode records the merge as usual.
func TestBuildBatchMemberAlreadyInBase(t *testing.T) {
	b := newBatchRepo(t)
	root := b.fake.get(b.base).Parents[0]
	b.members = []machine.Member{{ID: 1, Head: root}}
	b.key = machine.BatchKey(b.base, b.members, attempt1)

	if build := b.build(t, forge.Squash); build.AlreadyMerged != 1 || build.Head != "" || build.Commits != nil {
		t.Fatalf("squash build %+v, want #1 already merged", build)
	}
	if got := b.fake.ref("heads/" + machine.BatchBranch(b.key)); got != "" {
		t.Fatalf("the batch branch was pushed at %s", got)
	}

	build := b.build(t, forge.Merge)
	b.checkBuilt(t, build)
	// GitHub answers 204 when there is nothing to merge; the commit keeps base's tree.
	if tree := b.fake.get(build.Head).Tree; tree != "t1" {
		t.Fatalf("tree %s, want base's t1", tree)
	}
	for _, method := range []forge.MergeMethod{forge.Squash, forge.Merge} {
		t.Run("candidate/"+string(method), func(t *testing.T) {
			newBase := b.fake.commit("update pins", "pins-t1", b.base)
			key := machine.BatchKey(newBase, b.members, attempt1)
			candidate, err := b.f.BuildCandidate(t.Context(), key, newBase, b.members, method)
			if err != nil {
				t.Fatal(err)
			}
			if method == forge.Squash {
				if candidate.AlreadyMerged != 1 || candidate.Head != "" || candidate.Commits != nil {
					t.Fatalf("squash candidate %+v, want #1 already merged", candidate)
				}
				return
			}
			if candidate.AlreadyMerged != 0 || candidate.Head == "" || !slices.Equal(candidate.Commits, []string{candidate.Head}) {
				t.Fatalf("merge candidate %+v, want one commit", candidate)
			}
			c := b.fake.get(candidate.Head)
			if c.Tree != "pins-t1" || !slices.Equal(c.Parents, []string{newBase, root}) {
				t.Fatalf("merge candidate commit %+v, want the new base's tree and parents [%s %s]", c, newBase, root)
			}
		})
	}
}

// A change already on main under another commit (an earlier squash of it) merges cleanly
// and leaves the tree as it was.
func TestSquashOfMergedChangeIsRefused(t *testing.T) {
	b := newBatchRepo(t)
	b.fake.applied[b.members[1].Head] = true
	refs := maps.Clone(b.fake.refs)

	build := b.build(t, forge.Squash)
	if build.AlreadyMerged != 2 || build.Head != "" || build.Commits != nil {
		t.Fatalf("build %+v, want #2 already merged", build)
	}
	if !maps.Equal(b.fake.refs, refs) {
		t.Fatalf("refs after the refusal %v, before %v", b.fake.refs, refs)
	}
}

func TestTreeListsLeaves(t *testing.T) {
	fake := newFake(t)
	fake.listings["t1"] = []map[string]any{
		{"path": "pins", "mode": "040000", "type": "tree", "sha": "d1"},
		{"path": "pins/a.txt", "mode": "100644", "type": "blob", "sha": "b1"},
		{"path": "vendor/lib", "mode": "160000", "type": "commit", "sha": "c1"},
	}
	head := fake.commit("main", "t1")
	entries, err := fake.forge(t).Tree(t.Context(), head)
	if err != nil {
		t.Fatal(err)
	}
	want := []forge.Entry{{Path: "pins/a.txt", Mode: "100644", Type: "blob", SHA: "b1"}, {Path: "vendor/lib", Mode: "160000", Type: "commit", SHA: "c1"}}
	if !slices.Equal(entries, want) {
		t.Fatalf("entries %+v, want %+v", entries, want)
	}
}

func TestTreeTruncatedIsIncomplete(t *testing.T) {
	fake := newFake(t)
	fake.listings["t1"] = []map[string]any{{"path": "a", "mode": "100644", "type": "blob", "sha": "b1"}}
	fake.truncated["t1"] = true
	head := fake.commit("main", "t1")
	if _, err := fake.forge(t).Tree(t.Context(), head); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("error %v, want ErrIncomplete", err)
	}
}

func TestCandidatePushesNoBatchBranch(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Squash, forge.Merge} {
		t.Run(string(method), func(t *testing.T) {
			b := newBatchRepo(t)
			build, err := b.f.BuildCandidate(t.Context(), b.key, b.base, b.members, method)
			if err != nil {
				t.Fatal(err)
			}
			if build.Head == "" || len(build.Commits) != len(b.members) || build.Commits[len(build.Commits)-1] != build.Head {
				t.Fatalf("build %+v", build)
			}
			for _, r := range b.fake.requests {
				if r.Method != http.MethodGet && strings.Contains(r.Path, "mq/batch-") {
					t.Fatalf("%s %s wrote a batch branch", r.Method, r.Path)
				}
				if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/git/refs") && strings.Contains(fmt.Sprint(r.Body["ref"]), "mq/batch-") {
					t.Fatalf("created a batch branch: %v", r.Body)
				}
			}
			if got := b.fake.ref("heads/mq/tmp-" + b.key[:16]); got != build.Head {
				t.Fatalf("mq/tmp at %s, want %s", got, build.Head)
			}
			// The same commits BuildBatch makes.
			other := newBatchRepo(t)
			if batch := other.build(t, method); !slices.Equal(batch.Commits, build.Commits) {
				t.Fatalf("candidate %v, batch %v", build.Commits, batch.Commits)
			}
		})
	}
}

// A new key over the same base and members makes new commits throughout, so nothing
// keyed on a commit (runs, replays) is shared between attempts.
var attempt1 = time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

func TestBuildBatchKeyMakesNewCommits(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Squash, forge.Merge} {
		t.Run(string(method), func(t *testing.T) {
			b := newBatchRepo(t)
			first := b.build(t, method)
			b.checkBuilt(t, first)
			b.key = machine.BatchKey(b.base, b.members, attempt1.Add(time.Minute))
			second := b.build(t, method)
			b.checkBuilt(t, second)

			for _, build := range []struct {
				machine.Build
				key string
			}{{first, machine.BatchKey(b.base, b.members, attempt1)}, {second, b.key}} {
				for _, c := range build.Commits {
					if !hasTrailer(b.fake.get(c).Message, "mq-batch: "+build.key) {
						t.Errorf("commit %s lacks the trailer for %s: %q", c, build.key, b.fake.get(c).Message)
					}
				}
			}
			for i := range first.Commits {
				if first.Commits[i] == second.Commits[i] {
					t.Errorf("commit %d is %s under both keys", i, first.Commits[i])
				}
			}
		})
	}
}

func TestBuildBatchReturnsExistingBuild(t *testing.T) {
	b := newBatchRepo(t)
	built := b.build(t, forge.Squash)
	writes := len(b.fake.writes())

	again := b.build(t, forge.Squash)
	if again.Head != built.Head || !slices.Equal(again.Commits, built.Commits) {
		t.Fatalf("second build %+v, first %+v", again, built)
	}
	if n := len(b.fake.writes()); n != writes {
		t.Fatalf("returning the existing build wrote %d times", n-writes)
	}
}

func TestBuildBatchRebuildsForeignBranch(t *testing.T) {
	for name, message := range map[string]func(key string) string{
		"no trailer":           func(string) string { return "someone else's commit" },
		"trailer, short chain": func(key string) string { return "one commit\n\nmq-batch: " + key },
	} {
		t.Run(name, func(t *testing.T) {
			b := newBatchRepo(t)
			foreign := b.fake.commit(message(b.key), "tx", b.base)
			b.fake.setRef("heads/"+machine.BatchBranch(b.key), foreign)

			build := b.build(t, forge.Squash)
			if build.Head == foreign {
				t.Fatal("returned the foreign branch")
			}
			b.checkBuilt(t, build)
		})
	}
}

func TestBuildBatchConflict(t *testing.T) {
	b := newBatchRepo(t)
	b.fake.conflicts[b.members[1].Head] = true
	refs := map[string]string{}
	for name, sha := range b.fake.refs {
		refs[name] = sha
	}

	build := b.build(t, forge.Squash)
	if build.Conflict != 2 || build.Head != "" || build.Commits != nil {
		t.Fatalf("build %+v, want a conflict on #2", build)
	}
	if len(b.fake.refs) != len(refs) {
		t.Fatalf("refs after a conflict %v, before %v", b.fake.refs, refs)
	}
	for name, sha := range refs {
		if b.fake.refs[name] != sha {
			t.Fatalf("%s moved", name)
		}
	}
	for _, w := range b.fake.writes() {
		if w.Method == http.MethodPost && strings.HasSuffix(w.Template, "/git/refs") && !strings.Contains(w.Body["ref"].(string), "mq/tmp-") {
			t.Fatalf("a conflict pushed %v", w.Body["ref"])
		}
	}
}

func TestTrailers(t *testing.T) {
	for _, c := range []struct{ message, want string }{
		{"Title", "Title\n\nmq-batch: k"},
		{"Title\n\nBody text.", "Title\n\nBody text.\n\nmq-batch: k"},
		{"Title\n\nBody.\n\nCo-authored-by: A <a@example.com>", "Title\n\nBody.\n\nCo-authored-by: A <a@example.com>\nmq-batch: k"},
		{"Fix: a thing", "Fix: a thing\n\nmq-batch: k"},
	} {
		got := withTrailer(c.message, "mq-batch: k")
		if got != c.want {
			t.Errorf("withTrailer(%q) = %q, want %q", c.message, got, c.want)
		}
		if !hasTrailer(got, "mq-batch: k") {
			t.Errorf("hasTrailer(%q) = false", got)
		}
	}
	if hasTrailer("Title\n\nmq-batch: k\n\nMore text", "mq-batch: k") {
		t.Error("a key outside the last paragraph counted")
	}
}

func TestBuildCommitAuthorship(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Merge, forge.Squash} {
		t.Run(string(method), func(t *testing.T) {
			b := newBatchRepo(t)
			source := func(id int, name, email, sha string) any {
				return map[string]any{"sha": sha, "author": map[string]any{"id": id},
					"commit": map[string]any{"author": map[string]any{"name": name, "email": email}}}
			}
			writer := source(42, "Writer", "writer@example.com", "writer")
			b.fake.pulls[1].Commits = []any{writer, source(43, "A", "A@example.com", "a"),
				source(44, "B", "b@example.com", "b"), source(44, "B again", "b-alias@example.com", b.members[0].Head)}
			// The second PR moved after the queue pinned its member head.
			b.fake.pulls[2].Head = b.fake.commit("new head", "new tree", b.members[1].Head)
			b.fake.pulls[2].Commits = []any{source(45, "New Author", "new@example.com", b.fake.pulls[2].Head)}
			b.fake.comparisons = map[string][]any{b.base + "..." + b.members[1].Head: {
				source(42, "Writer", "hidden@example.com", b.members[1].Head),
				source(46, "Pinned Author", "pinned@example.com", "previous"),
			}}
			b.fake.pageSize = 2
			first := b.build(t, method)
			retry, err := b.f.BuildCandidate(t.Context(), b.key, b.base, b.members, method)
			if err != nil || retry.Head != first.Head || !slices.Equal(retry.Commits, first.Commits) {
				t.Fatalf("independent rebuild: %+v %v, want %+v", retry, err, first)
			}
			for i, sha := range first.Commits {
				c := b.fake.get(sha)
				wantEmail := []string{"writer@example.com", "42+writer@users.noreply.github.com"}[i]
				if c.Author["name"] != "Change Writer" || c.Author["email"] != wantEmail || c.Author["date"] != fakeDate {
					t.Errorf("commit %d author: %v", i, c.Author)
				}
				if c.Committer["name"] != "Queue Bot" || c.Committer["email"] != "queue@example.com" || c.Committer["date"] != fakeDate {
					t.Errorf("commit %d committer: %v", i, c.Committer)
				}
				want := "mq-batch: " + b.key
				if i == 0 {
					want = "Add one (#1)\n\nWhy one.\n\nCo-authored-by: A <a@example.com>\nCo-authored-by: B <b@example.com>\n" + want
				} else {
					want = "Add two (#2)\n\nCo-authored-by: Pinned Author <pinned@example.com>\n" + want
				}
				if c.Message != want {
					t.Errorf("commit %d message %q, want %q", i, c.Message, want)
				}
			}
		})
	}
}

func TestRetryAfterDescriptionEdit(t *testing.T) {
	for _, candidate := range []bool{false, true} {
		b := newBatchRepo(t)
		build := b.f.BuildBatch
		if candidate {
			build = b.f.BuildCandidate
		}
		first, err := build(t.Context(), b.key, b.base, b.members, forge.Squash)
		if err != nil {
			t.Fatal(err)
		}
		writes := len(b.fake.writes())
		b.fake.pulls[1].Title = "Edited"
		b.fake.pulls[1].Body = "Edited body"
		again, err := build(t.Context(), b.key, b.base, b.members, forge.Squash)
		if err != nil || !slices.Equal(first.Commits, again.Commits) || len(b.fake.writes()) != writes {
			t.Fatalf("candidate=%v: retry %+v, %v, want %+v without writes", candidate, again, err, first)
		}
	}
}

func TestIdenticalRecordRace(t *testing.T) {
	f := newFake(t).forge(t)
	parent, err := f.WriteRecord(t.Context(), []byte("{}"), "", "init")
	if err != nil {
		t.Fatal(err)
	}
	write := func() error {
		_, err := f.WriteRecord(t.Context(), []byte("{}"), parent, "starting replay")
		return err
	}
	if err := write(); err != nil {
		t.Fatal(err)
	}
	if err := write(); !errors.Is(err, forge.ErrNotFastForward) {
		t.Fatalf("second write: %v", err)
	}
}

// deadlineTransport interrupts the third merge or the read immediately after it.
type deadlineTransport struct {
	http.RoundTripper
	merges     int
	afterMerge bool
}

func (d *deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/merges") {
		d.merges++
		if d.merges == 3 && !d.afterMerge {
			r.Body.Close()
			return nil, context.DeadlineExceeded
		}
	}
	if d.afterMerge && d.merges == 3 && strings.HasSuffix(r.URL.Path, "/pulls/3") {
		return nil, context.DeadlineExceeded
	}
	return d.RoundTripper.RoundTrip(r)
}

func TestBuildBatchResumesAfterDeadline(t *testing.T) {
	testBatchResume(t, false)
}

func TestBuildBatchResumeDropsInterruptedMerge(t *testing.T) {
	testBatchResume(t, true)
}

func testBatchResume(t *testing.T, afterMerge bool) {
	t.Helper()
	b := newBatchRepo(t)
	for _, id := range []int{3, 4} {
		title := fmt.Sprintf("Add %d", id)
		head := b.fake.commit(title, fmt.Sprintf("t%d", id+1), b.base)
		b.fake.pulls[id] = &fakePull{Number: id, Title: title, Head: head, Base: "main", State: "open"}
		b.members = append(b.members, machine.Member{ID: id, Head: head})
	}
	b.key = machine.BatchKey(b.base, b.members, attempt1)
	cfg := b.f.cfg
	cfg.HTTPClient = &http.Client{Transport: &deadlineTransport{RoundTripper: cfg.HTTPClient.Transport, afterMerge: afterMerge}}
	first, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = first.BuildBatch(t.Context(), b.key, b.base, b.members, forge.Squash)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first build error %v, want deadline exceeded", err)
	}
	second := b.fake.ref("heads/mq/tmp-" + b.key[:16])
	if second == "" {
		t.Fatal("deadline deleted the scratch branch")
	}
	if afterMerge {
		merge := b.fake.get(second)
		if len(merge.Parents) != 2 || merge.Parents[1] != b.members[2].Head {
			t.Fatalf("expected interrupted merge of member 3, got %+v", merge)
		}
		second = merge.Parents[0]
	}
	prefix := []string{b.fake.get(second).Parents[0], second}
	writes := len(b.fake.writes())
	build := b.build(t, forge.Squash)
	b.checkBuilt(t, build)
	if !slices.Equal(build.Commits[:2], prefix) {
		t.Fatalf("resumed commits %v, want prefix %v", build.Commits, prefix)
	}
	var heads []string
	for _, w := range b.fake.writes()[writes:] {
		if strings.HasSuffix(w.Path, "/merges") {
			heads = append(heads, w.Body["head"].(string))
		}
	}
	if want := []string{b.members[2].Head, b.members[3].Head}; !slices.Equal(heads, want) {
		t.Fatalf("resumed merges %v, want %v", heads, want)
	}
}

func TestBuildBatchRebuildsForeignScratch(t *testing.T) {
	b := newBatchRepo(t)
	other := machine.BatchKey(b.base, b.members, attempt1.Add(time.Minute))
	foreign := b.fake.commit("one\n\nmq-batch: "+other, "tx", b.base)
	b.fake.setRef("heads/mq/tmp-"+b.key[:16], foreign)
	build := b.build(t, forge.Squash)
	b.checkBuilt(t, build)
	if !hasTrailer(b.fake.get(build.Commits[0]).Message, keyTrailer+b.key) {
		t.Fatal("reused a commit from another batch")
	}
}

func TestBuildBatchRejectsInvalidPrefix(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wrongBase bool
		count     int
	}{
		{"wrong base", true, 1},
		{"too many members", false, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBatchRepo(t)
			tip := b.base
			if tc.wrongBase {
				tip = b.fake.commit("another base", "other")
			}
			for range tc.count {
				tip = b.fake.commit("member\n\nmq-batch: "+b.key, "tx", tip)
			}
			b.fake.setRef("heads/mq/tmp-"+b.key[:16], tip)
			build := b.build(t, forge.Squash)
			b.checkBuilt(t, build)
			if b.fake.get(build.Commits[0]).Tree == "tx" {
				t.Fatal("reused an invalid prefix")
			}
		})
	}
}

func TestBuildBatchResumeChecksSquashAgainstPrefixTree(t *testing.T) {
	b := newBatchRepo(t)
	first := b.fake.commit("one\n\nmq-batch: "+b.key, "first tree", b.base)
	b.fake.setRef("heads/mq/tmp-"+b.key[:16], first)
	b.fake.applied[b.members[1].Head] = true
	build := b.build(t, forge.Squash)
	if build.AlreadyMerged != 2 || build.Head != "" {
		t.Fatalf("build %+v, want #2 already merged", build)
	}
}
