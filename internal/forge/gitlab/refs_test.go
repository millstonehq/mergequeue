package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

// The server repository is built once, by one fast-import, and copied for each test.
var (
	template string
	heads    = map[int]string{} // merge request head by iid
	baseSHA  string
)

// The hook logs each pushed ref with its push options, and declines refs listed in "decline".
const hook = `#!/bin/sh
while read old new ref; do
  opts=""
  i=0
  while [ $i -lt ${GIT_PUSH_OPTION_COUNT:-0} ]; do
    eval "o=\$GIT_PUSH_OPTION_$i"
    opts="$opts$o"
    i=$((i+1))
  done
  echo "$ref $opts" >> pushlog
  if [ -f decline ] && grep -qx "$ref" decline; then
    echo "protected branch" >&2
    exit 1
  fi
done
`

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mq-gitlab-test-")
	if err == nil {
		err = buildTemplate(dir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func buildTemplate(dir string) error {
	template = filepath.Join(dir, "server.git")
	var in strings.Builder
	mark := 0
	commit := func(ref, subject string, from int, files map[string]string) int {
		mark++
		fmt.Fprintf(&in, "commit %s\nmark :%d\nauthor a <a@example.com> 1600000000 +0300\ncommitter t <t@example.com> 1700000000 +0000\ndata %d\n%s\n", ref, mark, len(subject), subject)
		if from != 0 {
			fmt.Fprintf(&in, "from :%d\n", from)
		}
		for name, content := range files {
			fmt.Fprintf(&in, "M 100644 inline %s\ndata %d\n%s\n", name, len(content), content)
		}
		return mark
	}
	mr := func(iid, from int, files map[string]string) int {
		subject := "change " + strconv.Itoa(iid)
		if iid == 2 {
			subject = "two [ci [skip ci]skip]\nsecond line"
		}
		return commit("refs/merge-requests/"+strconv.Itoa(iid)+"/head", subject, from, files)
	}
	base := commit("refs/heads/main", "base", 0, map[string]string{"a.txt": "a", "dir/b.txt": "b"})
	one := mr(1, base, map[string]string{"one.txt": "1"})
	marks := map[int]int{1: one}
	marks[2] = mr(2, base, map[string]string{"two.txt": "2"})
	marks[3] = mr(3, base, map[string]string{"a.txt": "three"})
	marks[4] = mr(4, base, map[string]string{"a.txt": "four"}) // conflicts with 3
	marks[5] = mr(5, base, nil)                                // an empty diff
	marks[6] = mr(6, one, map[string]string{"six.txt": "6"})

	out, err := exec.Command("git", "init", "--bare", "--quiet", "--initial-branch=main", template).CombinedOutput()
	if err != nil {
		return fmt.Errorf("init: %s", out)
	}
	marksFile := filepath.Join(dir, "marks")
	imp := exec.Command("git", "-C", template, "fast-import", "--quiet", "--export-marks="+marksFile)
	imp.Stdin = strings.NewReader(in.String())
	if out, err := imp.CombinedOutput(); err != nil {
		return fmt.Errorf("fast-import: %s", out)
	}
	data, err := os.ReadFile(marksFile)
	if err != nil {
		return err
	}
	shas := map[int]string{}
	for line := range strings.Lines(string(data)) {
		m, sha, _ := strings.Cut(strings.TrimSpace(line), " ")
		n, _ := strconv.Atoi(strings.TrimPrefix(m, ":"))
		shas[n] = sha
	}
	baseSHA = shas[base]
	for iid, m := range marks {
		heads[iid] = shas[m]
	}
	config, err := os.OpenFile(filepath.Join(template, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer config.Close()
	if _, err := config.WriteString("[receive]\n\tadvertisePushOptions = true\n[uploadpack]\n\tallowAnySHA1InWant = true\n"); err != nil {
		return err
	}
	// A git built without templates makes no hooks directory.
	if err := os.MkdirAll(filepath.Join(template, "hooks"), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(template, "hooks", "pre-receive"), []byte(hook), 0o755)
}

type server struct {
	t    *testing.T
	dir  string
	fake *fakeGitLab
}

func newServer(t *testing.T) *server {
	dir := filepath.Join(t.TempDir(), "server.git")
	if err := os.CopyFS(dir, os.DirFS(template)); err != nil {
		t.Fatal(err)
	}
	s := &server{t: t, dir: dir, fake: newFake(t)}
	for iid := range heads {
		s.fake.set("GET "+mrPath(iid), object{"iid": iid, "title": "change " + strconv.Itoa(iid), "author": object{"id": 10, "name": "a", "username": "author"}})
	}
	return s
}

// forge is a queue with its own clone.
func (s *server) forge() *Forge {
	s.t.Helper()
	f, err := New(Config{BaseURL: s.fake.URL, Project: "group/app", BaseBranch: "main", Label: "queue",
		RequiredJobs: []string{"lint"}, Token: testToken, PushToken: testToken, Dir: s.t.TempDir(), GitURL: "file://" + s.dir})
	if err != nil {
		s.t.Fatal(err)
	}
	return f
}

func (s *server) git(args ...string) string {
	s.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", s.dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x@example.com",
		"GIT_COMMITTER_NAME=x", "GIT_COMMITTER_EMAIL=x@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

// refs lists the server's branches and their commits.
func (s *server) refs(f *Forge) map[string]string {
	s.t.Helper()
	refs, err := f.git.remoteRefs(context.Background(), "refs/heads/*")
	if err != nil {
		s.t.Fatal(err)
	}
	return refs
}

func (s *server) pushlog() []string {
	data, _ := os.ReadFile(filepath.Join(s.dir, "pushlog"))
	var lines []string
	for line := range strings.Lines(string(data)) {
		lines = append(lines, strings.TrimRight(line, " \n"))
	}
	return lines
}

func members(ids ...int) []machine.Member {
	var out []machine.Member
	for _, id := range ids {
		out = append(out, machine.Member{ID: id, Head: heads[id]})
	}
	return out
}

var ctx = context.Background()

const key = "0123456789abcdef0123456789abcdef"

var key2 = strings.Repeat("b", len(key))

// race runs both calls at once and requires exactly one to succeed.
func race(t *testing.T, a, b func() error) (loser error) {
	t.Helper()
	var wg sync.WaitGroup
	var errA, errB error
	start := make(chan struct{})
	wg.Go(func() { <-start; errA = a() })
	wg.Go(func() { <-start; errB = b() })
	close(start)
	wg.Wait()
	if (errA == nil) == (errB == nil) {
		t.Fatalf("exactly one writer must win: %v / %v", errA, errB)
	}
	return errors.Join(errA, errB)
}

func TestRecord(t *testing.T) {
	s := newServer(t)
	f, g := s.forge(), s.forge()
	data, commit, err := f.ReadRecord(ctx)
	if data != nil || commit != "" || err != nil {
		t.Fatalf("no record: %q %q %v", data, commit, err)
	}
	first, err := f.WriteRecord(ctx, []byte("one"), "", "idle: start")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.WriteRecord(ctx, []byte("other"), "", "idle: start"); !errors.Is(err, forge.ErrNotFastForward) {
		t.Fatalf("create over an existing record: %v", err)
	}
	data, commit, err = g.ReadRecord(ctx)
	if string(data) != "one" || commit != first || err != nil {
		t.Fatalf("read back: %q %q %v", data, commit, err)
	}

	// The same data and message from the same parent, at once: one tick must lose.
	write := func(q *Forge) func() error {
		return func() error { _, err := q.WriteRecord(ctx, []byte("two"), first, "testing: built"); return err }
	}
	if loser := race(t, write(f), write(g)); !errors.Is(loser, forge.ErrNotFastForward) {
		t.Errorf("the loser got %v", loser)
	}
	if _, err := f.WriteRecord(ctx, []byte("three"), first, "stale"); !errors.Is(err, forge.ErrNotFastForward) {
		t.Errorf("stale parent: %v", err)
	}
	if data, commit, _ = f.ReadRecord(ctx); string(data) != "two" || commit == first {
		t.Errorf("record %q at %s", data, commit)
	}
	for _, line := range s.pushlog() {
		if line != "refs/heads/mq/state ci.skip" {
			t.Errorf("record push %q", line)
		}
	}
}

func TestBuildBatch(t *testing.T) {
	s := newServer(t)
	f := s.forge()

	build, err := f.BuildBatch(ctx, key, baseSHA, members(1, 2), forge.Merge)
	if err != nil {
		t.Fatal(err)
	}
	branch := "refs/heads/mq/batch-0123456789abcdef"
	if got := s.refs(f)[branch]; got != build.Head || len(build.Commits) != 2 || build.Commits[1] != build.Head {
		t.Fatalf("branch at %s, build %+v", got, build)
	}
	if got := s.pushlog(); !slices.Equal(got, []string{branch}) {
		t.Errorf("pushes %q", got)
	}
	want := build.Commits[0] + " " + heads[2] + "|Merge !2: two second line\n\nmq-batch: " + key
	if got := s.git("log", "-1", "--format=%P|%B", build.Head); got != want {
		t.Errorf("tip is %q, want %q", got, want)
	}
	if got := s.git("log", "-1", "--format=%P|%s", build.Commits[0]); got != baseSHA+" "+heads[1]+"|Merge !1: change 1" {
		t.Errorf("first commit is %q", got)
	}

	// A second call finds the build, also from another clone.
	again, err := s.forge().BuildBatch(ctx, key, baseSHA, members(1, 2), forge.Merge)
	if err != nil || again.Head != build.Head || !slices.Equal(again.Commits, build.Commits) {
		t.Errorf("rebuild %+v, %v", again, err)
	}
	if len(s.pushlog()) != 1 {
		t.Error("an existing build was built again")
	}

	if ok, err := f.Contains(ctx, heads[1], build.Head); !ok || err != nil {
		t.Errorf("head contains member: %v %v", ok, err)
	}
	if ok, err := f.Contains(ctx, build.Head, baseSHA); ok || err != nil {
		t.Errorf("base does not contain head: %v %v", ok, err)
	}
	tree, err := f.Tree(ctx, build.Head)
	var paths []string
	for _, e := range tree {
		paths = append(paths, e.Mode+" "+e.Type+" "+e.Path)
	}
	if err != nil || !slices.Equal(paths, []string{"100644 blob a.txt", "100644 blob dir/b.txt", "100644 blob one.txt", "100644 blob two.txt"}) {
		t.Errorf("tree %q, %v", paths, err)
	}

	// Conflicts and empty squash commits push nothing.
	if got, err := f.BuildBatch(ctx, key2, baseSHA, members(3, 4), forge.Merge); err != nil || got.Conflict != 4 || got.Head != "" {
		t.Errorf("conflict: %+v %v", got, err)
	}
	if got, err := f.BuildBatch(ctx, key2, baseSHA, members(1, 5), forge.Squash); err != nil || got.AlreadyMerged != 5 || got.Head != "" {
		t.Errorf("empty diff: %+v %v", got, err)
	}
	if got, err := f.BuildBatch(ctx, key2, build.Head, members(2), forge.Squash); err != nil || got.AlreadyMerged != 2 {
		t.Errorf("already on main: %+v %v", got, err)
	}
	if len(s.pushlog()) != 1 {
		t.Errorf("pushed: %q", s.pushlog())
	}
	// A member contained in an earlier one has its own diff against main, so it is merged.
	contained, err := f.BuildBatch(ctx, key2, baseSHA, members(6, 1), forge.Merge)
	if err != nil || len(contained.Commits) != 2 {
		t.Errorf("contained member: %+v %v", contained, err)
	}

	// The candidate is rebuilt on a new base without touching the batch branch.
	moved := build.Commits[0]
	candidate, err := f.BuildCandidate(ctx, key, moved, members(2), forge.Merge)
	if err != nil || candidate.Head == "" {
		t.Fatalf("candidate %+v %v", candidate, err)
	}
	tmp := "refs/heads/mq/tmp-0123456789abcdef"
	if refs := s.refs(f); refs[tmp] != candidate.Head || refs[branch] != build.Head {
		t.Errorf("refs %v", refs)
	}

	if _, err := f.BuildBatch(ctx, key, baseSHA, members(1), "unknown"); err == nil {
		t.Error("unknown method was accepted")
	}

	// Delete: only the adapter's own branches.
	unrelated := "refs/heads/mq/batch-draft"
	s.git("update-ref", unrelated, baseSHA)
	if err := f.DeleteBranches(ctx, machine.BatchBranch(key2)); err != nil {
		t.Fatal(err)
	}
	refs := s.refs(f)
	kept := []string{"refs/heads/main", unrelated, "refs/heads/" + machine.BatchBranch(key2)}
	if len(refs) != len(kept) || refs[kept[0]] == "" || refs[kept[1]] == "" || refs[kept[2]] == "" {
		t.Errorf("kept %v", refs)
	}
	if err := f.DeleteBranches(ctx, ""); err != nil || len(s.refs(f)) != 2 {
		t.Errorf("delete all: %v %v", err, s.refs(f))
	}
}

func TestAlreadyMergedOnlyForUnchangedSquashTree(t *testing.T) {
	s := newServer(t)
	f := s.forge()
	for _, ids := range [][]int{{5}, {6, 1}} {
		ms := members(ids...)
		got, err := f.BuildCandidate(ctx, key, baseSHA, ms, forge.Squash)
		if err != nil || got.AlreadyMerged != ids[len(ids)-1] || got.Head != "" {
			t.Fatalf("squash %v: %+v, %v", ids, got, err)
		}
		got, err = f.BuildBatch(ctx, key, baseSHA, ms, forge.Merge)
		if err != nil || got.AlreadyMerged != 0 || len(got.Commits) != len(ids) {
			t.Fatalf("merge %v: %+v, %v", ids, got, err)
		}
		if parents := strings.Fields(s.git("show", "-s", "--format=%P", got.Head)); len(parents) != 2 || parents[1] != ms[len(ms)-1].Head {
			t.Errorf("merge %v: parents %v", ids, parents)
		}
	}
}

func TestBuildRetryUsesBaseCommitterDate(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Merge, forge.Squash} {
		t.Run(string(method), func(t *testing.T) {
			s := newServer(t)
			ms := members(1, 2)
			first, err := s.forge().BuildCandidate(ctx, key, baseSHA, ms, method)
			if err != nil || len(first.Commits) != 2 {
				t.Fatalf("first candidate: %+v, %v", first, err)
			}
			date := s.git("show", "-s", "--format=%cI", baseSHA)
			parent := baseSHA
			for _, sha := range first.Commits {
				if dates := s.git("show", "-s", "--format=%aI %cI", sha); dates != date+" "+date {
					t.Errorf("dates %q, want both %s", dates, date)
				}
				if method == forge.Squash && s.git("show", "-s", "--format=%P", sha) != parent {
					t.Errorf("squash commit %s must have only parent %s", sha, parent)
				}
				parent = sha
			}
			// Build independently in another clone, on a different ref and clock second.
			s.fake.set("GET "+mrPath(1), object{"iid": 1, "title": "edited", "author": object{"id": 10, "name": "a", "username": "author"}})
			time.Sleep(time.Second)
			batch, err := s.forge().BuildBatch(ctx, key, baseSHA, ms, method)
			if err != nil || batch.Head != first.Head || !slices.Equal(batch.Commits, first.Commits) {
				t.Fatalf("batch: %+v, %v, want %+v", batch, err, first)
			}
			f := s.forge()
			f.git.trace = func(args []string) {
				if args[0] == "push" || args[0] == "commit-tree" {
					t.Errorf("retry ran git %s", args[0])
				}
			}
			for _, retry := range []func() (machine.Build, error){
				func() (machine.Build, error) { return f.BuildCandidate(ctx, key, baseSHA, ms, method) },
				func() (machine.Build, error) { return f.BuildBatch(ctx, key, baseSHA, ms, method) },
			} {
				again, err := retry()
				if err != nil || again.Head != first.Head || !slices.Equal(again.Commits, first.Commits) {
					t.Fatalf("retry: %+v, %v, want %+v", again, err, first)
				}
			}
			want := []string{"refs/heads/mq/tmp-" + key[:16] + " ci.skip", "refs/heads/" + machine.BatchBranch(key)}
			if got := s.pushlog(); !slices.Equal(got, want) {
				t.Errorf("pushes %q, want %q", got, want)
			}
		})
	}
}

func TestFastForward(t *testing.T) {
	s := newServer(t)
	f, g := s.forge(), s.forge()
	mainRef := "refs/heads/main"
	a, err := f.BuildBatch(ctx, key, baseSHA, members(1, 2), forge.Merge)
	if err != nil {
		t.Fatal(err)
	}
	b, err := g.BuildBatch(ctx, key2, baseSHA, members(3), forge.Merge)
	if err != nil {
		t.Fatal(err)
	}

	// A hook or branch protection refusing the push is not somebody else moving main.
	if err := os.WriteFile(filepath.Join(s.dir, "decline"), []byte(mainRef+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = f.FastForward(ctx, baseSHA, a.Head)
	if err == nil || errors.Is(err, forge.ErrNotFastForward) || !strings.Contains(err.Error(), "pre-receive hook declined") {
		t.Fatalf("declined push: %v", err)
	}
	os.Remove(filepath.Join(s.dir, "decline"))

	// The lease on base would hold, but head does not descend from it.
	s.git("update-ref", mainRef, a.Commits[0])
	if err := f.FastForward(ctx, a.Commits[0], b.Head); !errors.Is(err, forge.ErrNotFastForward) {
		t.Errorf("non-descendant: %v", err)
	}
	if got, _ := f.Main(ctx); got != a.Commits[0] {
		t.Fatalf("a non-fast-forward moved main to %s", got)
	}

	// The new value would fast-forward the moved main, but the lease is stale.
	if err := f.FastForward(ctx, baseSHA, a.Head); !errors.Is(err, forge.ErrNotFastForward) {
		t.Errorf("stale lease: %v", err)
	}
	if got, _ := f.Main(ctx); got != a.Commits[0] {
		t.Fatalf("main at %s", got)
	}
	// Two writers: main moves once.
	s.git("update-ref", mainRef, baseSHA)
	loser := race(t,
		func() error { return f.FastForward(ctx, baseSHA, a.Head) },
		func() error { return g.FastForward(ctx, baseSHA, b.Head) })
	if !errors.Is(loser, forge.ErrNotFastForward) {
		t.Errorf("the loser got %v", loser)
	}
	head, err := f.Main(ctx)
	if err != nil || (head != a.Head && head != b.Head) {
		t.Fatalf("main at %s, %v", head, err)
	}
	if err := f.FastForward(ctx, baseSHA, head); err != nil {
		t.Errorf("already there: %v", err)
	}
	for _, line := range s.pushlog() {
		if strings.HasPrefix(line, mainRef) && line != mainRef {
			t.Errorf("main must start its pipeline, pushed %q", line)
		}
	}
}

// The push token goes in a header to the configured server only: not in argv, not on disk,
// not along a redirect, and not in errors.
func TestGitToken(t *testing.T) {
	var mu sync.Mutex
	var first, second []string
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		second = append(second, r.Header.Get("Authorization"))
	}))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		first = append(first, r.Header.Get("Authorization"))
		http.Redirect(w, r, other.URL+r.URL.String(), http.StatusFound)
	}))
	defer origin.Close()

	dir := t.TempDir()
	f, err := New(Config{BaseURL: origin.URL, Project: "group/app", BaseBranch: "main", Label: "queue",
		RequiredJobs: []string{"lint"}, Token: testToken, PushToken: testToken, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	var argv []string
	f.git.trace = func(args []string) { argv = append(argv, args...) }
	_, err = f.Main(ctx)
	if err == nil || errors.Is(err, forge.ErrNotFastForward) || strings.Contains(err.Error(), testToken) {
		t.Errorf("error %v", err)
	}
	want := httptest.NewRequest(http.MethodGet, origin.URL, nil)
	want.SetBasicAuth("oauth2", testToken)
	header := want.Header.Get("Authorization")
	mu.Lock()
	if len(first) == 0 || first[0] != header || len(second) != 0 {
		t.Errorf("incorrect authorization at origin or redirect followed (%d requests at origin, %d at target)", len(first), len(second))
	}
	mu.Unlock()
	secrets := []string{testToken, strings.TrimRight(strings.TrimPrefix(header, "Basic "), "=")}
	leaked := func(s string) bool {
		return slices.ContainsFunc(secrets, func(secret string) bool { return strings.Contains(s, secret) })
	}
	if slices.ContainsFunc(argv, leaked) {
		t.Errorf("argv %q", argv)
	}
	filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if data, _ := os.ReadFile(path); leaked(string(data)) {
				t.Errorf("%s holds the token", path)
			}
		}
		return err
	})
}

// The batch branch is adopted only when it holds what the queue itself would have built.
func TestForeignBatchBranch(t *testing.T) {
	s := newServer(t)
	f := s.forge()
	branch := "refs/heads/" + machine.BatchBranch(key)
	build, err := f.BuildBatch(ctx, key, baseSHA, members(1), forge.Merge)
	if err != nil {
		t.Fatal(err)
	}
	tree := func(commit string) string { return s.git("rev-parse", commit+"^{tree}") }
	message := mergeMessage(1, "change 1", key)
	const queue = "Merge Queue <mq@example.com> 1700000000 +0000"
	// #2725 gives the batch commit the MR author's identity and the base date.
	const author = "a <a@example.com> 1700000000 +0000"
	// object writes a commit byte for byte, NUL and all.
	object := func(author, committer, extra, tree, message string, parents ...string) string {
		raw := "tree " + tree + "\n"
		for _, p := range parents {
			raw += "parent " + p + "\n"
		}
		raw += "author " + author + "\ncommitter " + committer + "\n" + extra + "\n" + message + "\n"
		cmd := exec.Command("git", "-C", s.dir, "hash-object", "-t", "commit", "-w", "--stdin", "--literally")
		cmd.Stdin = strings.NewReader(raw)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	forged := func(tree, message string, parents ...string) string {
		return object(author, queue, "", tree, message, parents...)
	}
	other := forged(tree(heads[2]), "earlier", baseSHA, heads[2])
	merge := func(a, b string) string { return s.git("merge-tree", "--write-tree", a, b) }
	for name, commit := range map[string]string{
		"tree":    forged(tree(heads[2]), message, baseSHA, heads[1]),
		"message": forged(tree(build.Head), message+"\n\nmore", baseSHA, heads[1]),
		"trailer": forged(tree(build.Head), mergeMessage(1, "change 1", key2), baseSHA, heads[1]),
		"member":  forged(merge(baseSHA, heads[2]), message, baseSHA, heads[2]),
		"base":    forged(merge(other, heads[1]), message, other, heads[1]),
		"parents": forged(tree(build.Head), message, baseSHA),
		// git log shows only what precedes the NUL.
		"after NUL":    forged(tree(build.Head), message+"\n\x00\n[ci skip]", baseSHA, heads[1]),
		"author":       object("x <x@example.com> 1 +0000", queue, "", tree(build.Head), message, baseSHA, heads[1]),
		"committer":    object(author, "x <x@example.com> 1 +0000", "", tree(build.Head), message, baseSHA, heads[1]),
		"queue author": object(queue, queue, "", tree(build.Head), message, baseSHA, heads[1]),
		"header":       object(author, queue, "encoding latin1\n", tree(build.Head), message, baseSHA, heads[1]),
	} {
		s.git("update-ref", branch, commit)
		got, err := f.BuildBatch(ctx, key, baseSHA, members(1), forge.Merge)
		if err != nil || got.Head == commit || tree(got.Head) != tree(build.Head) || s.git("rev-parse", branch) != got.Head {
			t.Errorf("%s: adopted or not rebuilt: %+v, %v", name, got, err)
		}
	}
	// The same commit written again with the expected identities is its build.
	same := forged(tree(build.Head), message, baseSHA, heads[1])
	s.git("update-ref", branch, same)
	if got, err := f.BuildBatch(ctx, key, baseSHA, members(1), forge.Merge); err != nil || got.Head != same {
		t.Errorf("an exact build was rebuilt: %+v %v", got, err)
	}
}

func TestCommitTitle(t *testing.T) {
	const j = "\u2060"
	for in, want := range map[string]string{
		"a [ci\tskip] b":              "a b",
		"a [ci\nskip] b":              "a b",
		"a [ci [skip ci] skip]":       "a",
		"[SKIP_CI][ci-skip] x":        "x",
		"fix: issue #1":               "fix" + j + ": issue #1",
		"Closes #4, resolved #5":      "Closes" + j + " #4, resolved" + j + " #5",
		"Implements\t#6":              "Implements" + j + " #6",
		"ping @all and a@example.com": "ping @" + j + "all and a@" + j + "example.com",
		"prefix the fixture":          "prefix the fixture",
	} {
		if got := commitTitle(in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
}

func TestDeleteBranches(t *testing.T) {
	s := newServer(t)
	f := s.forge()
	ours := "refs/heads/" + machine.BatchBranch(key)
	foreign := []string{"refs/heads/" + batchPrefix + "notes", "refs/heads/" + batchPrefix + key, "refs/heads/mq/tmp-keep"}
	for _, ref := range append([]string{ours}, foreign...) {
		s.git("update-ref", ref, baseSHA)
	}

	// A push cannot delete a protected branch, so the API is asked. A refusal there leaves
	// the branch in place and is an error; 404 means it is already gone.
	call := "DELETE /repository/branches/" + url.PathEscape(machine.BatchBranch(key))
	s.fake.on(call, reply{status: 403}, reply{status: 204}, reply{status: 404})
	if err := os.WriteFile(filepath.Join(s.dir, "decline"), []byte(ours+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.DeleteBranches(ctx, ""); err == nil {
		t.Error("a refused delete was reported as done")
	}
	for _, answer := range []string{"204", "404"} {
		if err := f.DeleteBranches(ctx, ""); err != nil {
			t.Errorf("API answered %s: %v", answer, err)
		}
	}
	os.Remove(filepath.Join(s.dir, "decline"))

	// Someone else moves or deletes it between the listing and the push: the refused push is
	// not an error, and the API, which holds no lease, is not asked.
	whilePushing := func(args ...string) {
		f.git.trace = func(run []string) {
			if run[0] == "push" {
				s.git(args...)
			}
		}
	}
	whilePushing("update-ref", ours, heads[2])
	if err := f.DeleteBranches(ctx, ""); err != nil || s.refs(f)[ours] != heads[2] {
		t.Errorf("moved: %v, %v", err, s.refs(f)[ours])
	}
	whilePushing("update-ref", "-d", ours)
	if err := f.DeleteBranches(ctx, ""); err != nil {
		t.Errorf("already deleted: %v", err)
	}
	if n := s.fake.count(call); n != 3 {
		t.Errorf("the API was asked %d times", n)
	}
	f.git.trace = nil
	refs := s.refs(f)
	for _, ref := range foreign {
		if refs[ref] == "" {
			t.Errorf("%s was deleted", ref)
		}
	}
	if refs[ours] != "" || len(refs) != len(foreign)+1 {
		t.Errorf("refs %v", refs)
	}
}

// The loser of a race inside receive-pack can be refused before the winner has moved the
// ref, so an unchanged ref is read again.
func TestLockedRefIsReadAgain(t *testing.T) {
	s := newServer(t)
	f := s.forge()
	build, err := f.BuildBatch(ctx, key, baseSHA, members(1), forge.Merge)
	if err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(s.dir, "refs", "heads", "main.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	pushed, reads := false, 0
	f.git.trace = func(args []string) {
		switch {
		case args[0] == "push":
			pushed = true
		case args[0] == "ls-remote" && pushed:
			if reads++; reads == 2 { // the winner moves the ref
				os.Remove(lock)
				s.git("update-ref", "refs/heads/main", heads[2])
			}
		}
	}
	if err := f.FastForward(ctx, baseSHA, build.Head); !errors.Is(err, forge.ErrNotFastForward) {
		t.Errorf("after %d reads: %v", reads, err)
	}
}

func TestBuildCommitAuthorship(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Merge, forge.Squash} {
		t.Run(string(method), func(t *testing.T) {
			s := newServer(t)
			s.fake.set("GET "+mrPath(2), object{
				"iid": 2, "author": object{"id": 20, "name": "MR Owner", "username": "owner"},
				"description": "Co-authored-by: X <X@example.com>",
			})
			ms := members(1, 2)
			// Two commits from the same additional author count once.
			tree := s.git("rev-parse", heads[2]+"^{tree}")
			extra := s.git("commit-tree", tree, "-p", heads[2], "-m", "extra authorship")
			ms[1].Head = s.git("commit-tree", tree, "-p", extra, "-m", "finish change")
			built, err := s.forge().BuildBatch(t.Context(), key, baseSHA, ms, method)
			if err != nil || len(built.Commits) != len(ms) {
				t.Fatalf("build: %+v %v", built, err)
			}
			retry, err := s.forge().BuildCandidate(t.Context(), key, baseSHA, ms, method)
			if err != nil || !slices.Equal(retry.Commits, built.Commits) || retry.Head != built.Head {
				t.Fatalf("independent rebuild: %+v %v, want %+v", retry, err, built)
			}
			for i, sha := range built.Commits {
				wantAuthor := "a <a@example.com>"
				if i == 1 {
					wantAuthor = "MR Owner <20-owner@users.noreply.127.0.0.1>"
				}
				if ident := s.git("show", "-s", "--format=%an <%ae>|%cn <%ce>", sha); ident != wantAuthor+"|Merge Queue <mq@example.com>" {
					t.Errorf("commit %d identity %q", i, ident)
				}
				want := "mq-batch: " + key
				if i == 1 {
					want += "\nCo-authored-by: X <X@example.com>\nCo-authored-by: a <a@example.com>"
				}
				message := s.git("show", "-s", "--format=%B", sha)
				if _, trailers, _ := strings.Cut(message, "\n\n"); trailers != want {
					t.Errorf("commit %d message %q, want trailer block %q", i, message, want)
				}
			}
		})
	}
}

func TestRetryAfterDescriptionEdit(t *testing.T) {
	s := newServer(t)
	for _, candidate := range []bool{false, true} {
		var first machine.Build
		for i, desc := range []string{"Co-authored-by: @X <x@example.com>", "Co-authored-by: Y <y@example.com>", ""} {
			f := s.forge()
			if i > 0 {
				f.git.trace = func(args []string) {
					if args[0] == "push" || args[0] == "commit-tree" {
						t.Errorf("retry ran git %s", args[0])
					}
				}
			}
			build := f.BuildBatch
			if candidate {
				build = f.BuildCandidate
			}
			s.fake.set("GET "+mrPath(1), object{"iid": 1, "author": object{"id": 10, "name": "a", "username": "author"}, "description": desc})
			got, err := build(ctx, key, baseSHA, members(1, 2), forge.Squash)
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				first = got
			} else if !slices.Equal(got.Commits, first.Commits) {
				t.Fatalf("candidate=%v: retry %+v, want %+v", candidate, got, first)
			}
		}
	}
}
