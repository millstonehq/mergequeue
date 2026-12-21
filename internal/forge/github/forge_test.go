package github

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
	"github.com/millstonehq/mergequeue/internal/tick"
)

func passing(name string, id int) map[string]any {
	return map[string]any{"id": id, "name": name, "status": "completed", "conclusion": "success"}
}

func TestChanges(t *testing.T) {
	fake := newFake(t)
	fake.pageSize = 2
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	add := func(n int, labels []string, events ...map[string]any) {
		fake.pulls[n] = &fakePull{Number: n, Title: "PR", Head: "head" + string(rune('0'+n)), Base: "main", State: "open", Labels: labels, Events: events}
	}
	// 1: relabeled; the newer labeled event counts, not the other label's.
	add(1, []string{"queue"}, labeled("queue", t0), labeled("queue", t0.Add(time.Hour)), labeled("other", t0.Add(2*time.Hour)))
	// 2: its check runs cannot be read.
	add(2, []string{"queue", "other"}, labeled("queue", t0))
	// 3: not labeled.
	add(3, nil)
	// 4: lint failed, then a label run skipped; unit is a commit status.
	add(4, []string{"queue"}, labeled("queue", t0))
	// 5: unit's newest status failed.
	add(5, []string{"queue"}, labeled("queue", t0))
	// 6: labeled, but the label event cannot be found.
	add(6, []string{"queue"})
	fake.pulls[7] = &fakePull{Number: 7, Head: "head7", Base: "release", State: "open", Labels: []string{"queue"}}

	fake.checkRuns["head1"] = []map[string]any{passing("lint", 1), passing("unit", 2)}
	fake.failReads["head2"] = true
	fake.checkRuns["head4"] = []map[string]any{
		{"id": 3, "name": "lint", "status": "completed", "conclusion": "failure"},
		{"id": 9, "name": "lint", "status": "completed", "conclusion": "skipped"},
	}
	fake.statuses["head4"] = []map[string]any{{"context": "unit", "state": "success"}}
	fake.checkRuns["head5"] = []map[string]any{passing("lint", 4)}
	fake.statuses["head5"] = []map[string]any{{"context": "unit", "state": "failure"}, {"context": "unit", "state": "success"}}
	fake.checkRuns["head6"] = []map[string]any{passing("lint", 5), passing("unit", 6)}

	f := fake.forge(t, "lint", "unit")
	got, err := f.Changes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]machine.Change{
		1: {ID: 1, Head: "head1", LabeledAt: t0.Add(time.Hour)},
		2: {ID: 2, Head: "head2", LabeledAt: t0},
		4: {ID: 4, Head: "head4", LabeledAt: t0},
		5: {ID: 5, Head: "head5", LabeledAt: t0},
		6: {ID: 6, Head: "head6"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d changes, want %d: %+v", len(got), len(want), got)
	}
	for _, c := range got {
		w, ok := want[c.ID]
		if c.ID == 2 {
			if _, err := f.Readiness(t.Context(), machine.Member{ID: c.ID, Head: c.Head}); err == nil {
				t.Error("expected unreadable checks")
			}
		} else if !c.LabeledAt.IsZero() {
			if result := readChecks(t, f, c); result.State != map[int]machine.CheckState{1: machine.Ready, 4: machine.Red, 5: machine.Red}[c.ID] {
				t.Errorf("PR %d: %+v", c.ID, result)
			}
		}
		if !ok || c.Head != w.Head || c.Readiness.State != machine.Unread || !c.LabeledAt.Equal(w.LabeledAt) {
			t.Errorf("got %+v, want %+v", c, w)
		}
	}
}

func TestComment(t *testing.T) {
	fake := newFake(t)
	fake.pulls[1] = &fakePull{Number: 1, State: "open", Comments: []string{"hello", "<!-- mq:excluded abc -->\nRemoved"}}
	f := fake.forge(t)
	if err := f.Comment(t.Context(), 1, "<!-- mq:excluded abc -->", "<!-- mq:excluded abc -->\nRemoved again"); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.pulls[1].Comments); n != 2 {
		t.Fatalf("posted a duplicate: %d comments", n)
	}
	if err := f.Comment(t.Context(), 1, "<!-- mq:merged def -->", "<!-- mq:merged def -->\nMerged"); err != nil {
		t.Fatal(err)
	}
	if c := fake.pulls[1].Comments; len(c) != 3 || !strings.Contains(c[2], "Merged") {
		t.Fatalf("comments %q", c)
	}
}

func TestRemoveLabel(t *testing.T) {
	fake := newFake(t)
	fake.pulls[1] = &fakePull{Number: 1, State: "open", Labels: []string{"queue", "other"}}
	f := fake.forge(t)
	if err := f.RemoveLabel(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if l := fake.pulls[1].Labels; len(l) != 1 || l[0] != "other" {
		t.Fatalf("labels %q", l)
	}
	// Removed already: GitHub answers 404, and the call succeeds.
	if err := f.RemoveLabel(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
}

func TestClose(t *testing.T) {
	fake := newFake(t)
	fake.pulls[1] = &fakePull{Number: 1, State: "open"}
	if err := fake.forge(t).Close(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if fake.pulls[1].State != "closed" {
		t.Fatalf("state %s", fake.pulls[1].State)
	}
}

func TestUpsertIssue(t *testing.T) {
	fake := newFake(t)
	fake.pulls[1] = &fakePull{Number: 1, Title: "Merge queue", State: "open"} // a PR with the title is not the issue
	f := fake.forge(t)
	ctx := t.Context()

	if err := f.UpsertIssue(ctx, "Merge queue", "idle", false); err != nil || len(fake.issues) != 0 {
		t.Fatalf("closing a missing issue: err %v, issues %d", err, len(fake.issues))
	}
	if err := f.UpsertIssue(ctx, "Merge queue", "idle", true); err != nil {
		t.Fatal(err)
	}
	if len(fake.issues) != 1 || fake.issues[1000].Body != "idle" {
		t.Fatalf("issues %+v", fake.issues)
	}
	before := len(fake.writes())
	if err := f.UpsertIssue(ctx, "Merge queue", "idle", true); err != nil || len(fake.writes()) != before {
		t.Fatalf("an unchanged issue was written: err %v", err)
	}
	if err := f.UpsertIssue(ctx, "Merge queue", "testing #3", true); err != nil || fake.issues[1000].Body != "testing #3" {
		t.Fatalf("edit: err %v, issue %+v", err, fake.issues[1000])
	}
	if err := f.UpsertIssue(ctx, "Merge queue", "", false); err != nil || fake.issues[1000].State != "closed" {
		t.Fatalf("close: err %v, issue %+v", err, fake.issues[1000])
	}
}

func TestSetStatus(t *testing.T) {
	fake := newFake(t)
	long := strings.Repeat("é", 200)
	if err := fake.forge(t).SetStatus(t.Context(), "abc", forge.Status{State: forge.StatusPending, Description: long, URL: "https://example.com/run/1"}); err != nil {
		t.Fatal(err)
	}
	got := fake.created[0]
	if got["context"] != "merge queue" || got["state"] != "pending" || got["sha"] != "abc" || got["target_url"] != "https://example.com/run/1" {
		t.Fatalf("status %v", got)
	}
	if d := got["description"].(string); len([]rune(d)) != 140 {
		t.Fatalf("description has %d characters", len([]rune(d)))
	}
}

func TestDeleteBranches(t *testing.T) {
	fake := newFake(t)
	for _, name := range []string{"main", "mq/state", "mq/batch-aaaa", "mq/batch-bbbb", "mq/tmp-cccc", "mq/batches"} {
		fake.refs["heads/"+name] = "c1"
	}
	if err := fake.forge(t).DeleteBranches(t.Context(), "mq/batch-bbbb"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"main", "mq/state", "mq/batch-bbbb", "mq/batches"} {
		if fake.ref("heads/"+name) == "" {
			t.Errorf("%s was deleted", name)
		}
	}
	for _, name := range []string{"mq/batch-aaaa", "mq/tmp-cccc"} {
		if fake.ref("heads/"+name) != "" {
			t.Errorf("%s was kept", name)
		}
	}
}

func TestTokens(t *testing.T) {
	fake := newFake(t)
	base := fake.commit("base", "t0")
	fake.refs["heads/main"] = base
	fake.pulls[1] = &fakePull{Number: 1, Title: "One", Head: fake.commit("one", "t1", base), Base: "main", State: "open"}
	f := fake.forge(t)
	if _, err := f.WriteRecord(t.Context(), []byte(`{}`), "", "init"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.BuildBatch(t.Context(), strings.Repeat("a", 64), base, []machine.Member{{ID: 1, Head: fake.pulls[1].Head}}, forge.Squash); err != nil {
		t.Fatal(err)
	}
	if err := f.SetStatus(t.Context(), base, forge.Status{State: forge.StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	for _, r := range fake.requests {
		want := forgeToken
		if r.Method != http.MethodGet && (strings.Contains(r.Template, "/git/") || strings.HasSuffix(r.Template, "/merges")) {
			want = pushToken
		}
		if r.Token != want {
			t.Errorf("%s %s used %s, want %s", r.Method, r.Path, r.Token, want)
		}
	}
}

func TestRetryOnRateLimit(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			message(w, http.StatusTooManyRequests, "slow down")
			return
		}
		reply(w, http.StatusOK, refJSON("heads/main", "abc"))
	}))
	t.Cleanup(srv.Close)
	f, err := New(ForgeConfig{Repository: "example/project", BaseBranch: "main", Label: "queue",
		BaseURL: srv.URL, Token: forgeToken, PushToken: pushToken, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if sha, err := f.Main(t.Context()); err != nil || sha != "abc" || calls.Load() != 2 {
		t.Fatalf("Main = %q, %v after %d calls", sha, err, calls.Load())
	}
}

func TestCancelledRequiredCheckReportsWhileIdle(t *testing.T) {
	fake := newFake(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	const check = "PR static checks"
	fake.refs["heads/main"] = "base"
	fake.pulls[1] = &fakePull{Number: 1, Head: "head", Base: "main", State: "open",
		Labels: []string{"queue"}, Events: []map[string]any{labeled("queue", now)}}
	fake.statuses["head"] = []map[string]any{{"context": "merge queue", "state": "pending", "description": "Waiting for its own required checks"}}
	fake.checkRuns["head"] = []map[string]any{{"id": 1, "name": check, "status": "completed", "conclusion": "cancelled"}}
	q := tick.Queue{Config: machine.Config{MaxBatch: 1, ReadyWithin: time.Minute}, Forge: fake.forge(t, check), Log: io.Discard}
	run := func() {
		t.Helper()
		result, err := q.Tick(t.Context(), now)
		if err != nil || !result.Idle {
			t.Fatalf("tick: %+v, %v", result, err)
		}
	}
	run()
	run()
	if len(fake.created) != 0 {
		t.Fatalf("cancelled run changed pending status: %v", fake.created)
	}
	now = now.Add(2 * time.Minute)
	run()
	if got := fake.created; len(got) != 1 || got[0]["state"] != "failure" || got[0]["description"] != "Removed: required check PR static checks has had no run for 1m0s" {
		t.Fatalf("expired status: %v", got)
	}
}
