package github

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

func queuedPulls(t *testing.T, n int) *fakeGitHub {
	f := newFake(t)
	for id := 1; id <= n; id++ {
		f.pulls[id] = &fakePull{Number: id, Head: fmt.Sprintf("head%d", id), Base: "main", State: "open", Labels: []string{"queue"}, Events: []map[string]any{labeled("queue", time.Unix(int64(id), 0))}}
	}
	return f
}

func TestChangesPages(t *testing.T) {
	const name = `build "linux" ($arch)`
	for _, n := range []int{pullsPerPage - 1, 2*pullsPerPage + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			fake := queuedPulls(t, n)
			for _, p := range fake.pulls {
				fake.checkRuns[p.Head] = []map[string]any{passing(name, 1)}
			}
			changes, err := fake.forge(t, name).Changes(t.Context())
			if err != nil || len(changes) != n {
				t.Fatalf("got %d changes, %v", len(changes), err)
			}
			for i, c := range changes {
				if c.ID != n-i || c.Readiness.State != machine.Unread {
					t.Fatalf("change %d = %+v", i, c)
				}
			}
			if len(fake.requests) != (n+pullsPerPage-1)/pullsPerPage {
				t.Fatalf("got %d requests for %d PRs", len(fake.requests), n)
			}
			for _, r := range fake.requests {
				if r.Method != "POST" || r.Path != "/graphql" || r.Token != forgeToken {
					t.Fatalf("unexpected request %s %s", r.Method, r.Path)
				}
				if strings.Contains(r.Body["query"].(string), "linux") {
					t.Fatal("check name interpolated into query")
				}
			}
		})
	}
}

// Every connection is read to its end: what decides readiness can lie past any page, and
// only a pull request with more than a page costs another request.
func TestChangesReadsPastEveryPage(t *testing.T) {
	fake := queuedPulls(t, 6)
	for _, p := range fake.pulls {
		fake.checkRuns[p.Head] = []map[string]any{passing("lint", 1)}
	}
	// PR 1: the newest run is in the suite after the first page of suites.
	fake.suiteCount["head1"] = suitesPerHead + 1
	fake.checkRuns["head1"] = nil
	for i := range suitesPerHead {
		fake.checkRuns["head1"] = append(fake.checkRuns["head1"], passing("lint", i+1))
	}
	fake.checkRuns["head1"] = append(fake.checkRuns["head1"], map[string]any{"id": int64(99), "name": "lint", "status": "completed", "conclusion": "failure"})
	// PR 2: the newest run is after the first page of runs in its suite.
	fake.checkRuns["head2"] = nil
	for i := range runsPerName {
		fake.checkRuns["head2"] = append(fake.checkRuns["head2"], passing("lint", i+1))
	}
	fake.checkRuns["head2"] = append(fake.checkRuns["head2"], map[string]any{"id": int64(99), "name": "lint", "status": "completed", "conclusion": "failure"})
	// PR 3: the queue label is older than a page of label events; PR 5's newest is in the
	// first page; PR 6 never had the queue label.
	fake.pulls[6].Events = nil
	for i := range labelEventsSeen {
		fake.pulls[3].Events = append(fake.pulls[3].Events, labeled("other", time.Unix(int64(i+10), 0)))
		fake.pulls[5].Events = append(fake.pulls[5].Events, labeled("queue", time.Unix(int64(i+10), 0)))
		fake.pulls[6].Events = append(fake.pulls[6].Events, labeled("other", time.Unix(int64(i+10), 0)), labeled("other", time.Unix(int64(i+50), 0)))
	}
	f := fake.forge(t, "lint")
	changes, err := f.Changes(t.Context())
	if err != nil || len(changes) != 6 {
		t.Fatalf("changes = %+v, %v", changes, err)
	}
	want := map[int]struct {
		ready   bool
		failed  string
		labeled int64
	}{
		1: {false, "required check lint concluded FAILURE", 1},
		2: {false, "required check lint concluded FAILURE", 2},
		3: {true, "", 3},
		4: {true, "", 4},
		5: {true, "", int64(labelEventsSeen + 9)},
		6: {false, "", 0},
	}
	for _, c := range changes {
		w := want[c.ID]
		labeled := int64(0)
		if !c.LabeledAt.IsZero() {
			labeled = c.LabeledAt.Unix()
		}
		var result machine.Readiness
		if labeled != 0 {
			result = readChecks(t, f, c)
		}
		if (result.State == machine.Ready) != w.ready || result.Reason != w.failed || labeled != w.labeled {
			t.Errorf("PR %d: ready %v, failed %q, labeled %d; want %+v", c.ID, result.State == machine.Ready, result.Reason, labeled, w)
		}
	}
	// One page of pull requests, five head reads and four overflow pages.
	if len(fake.requests) != 10 {
		t.Errorf("got %d requests, want 10", len(fake.requests))
	}
}

func TestChangesChecksAndStatuses(t *testing.T) {
	fake := queuedPulls(t, 2)
	fake.checkRuns["head1"] = []map[string]any{passing("lint", 1), passing("unit", 2)}
	fake.statuses["head1"] = []map[string]any{
		{"context": "lint", "state": "failure"},
		{"context": statusContext, "state": "pending", "description": "testing", "target_url": "https://example.org/build"},
	}
	fake.suiteCount["head2"] = 2
	fake.checkRuns["head2"] = []map[string]any{
		{"id": int64(152996351753), "name": "lint", "status": "completed", "conclusion": "timed_out"},
		passing("lint", 2),
	}
	fake.statuses["head2"] = []map[string]any{{"context": "unit", "state": "error"}}
	f := fake.forge(t, "lint", "unit")
	changes, err := f.Changes(t.Context())
	if err != nil || len(changes) != 2 {
		t.Fatalf("changes = %+v, %v", changes, err)
	}
	if c := changes[0]; readChecks(t, f, c).Reason != "required check lint concluded TIMED_OUT" {
		t.Errorf("newest run and failure order: %+v", c)
	}
	want := forge.Status{State: "pending", Description: "testing", URL: "https://example.org/build"}
	if c := changes[1]; readChecks(t, f, c).Reason != "required check lint concluded FAILURE" || c.QueueStatus != want {
		t.Errorf("status: %+v", c)
	}
}

// A list that fails after its first page is an error, never the pull requests read so far:
// a pull request left out would look unlabelled.
func TestChangesFailingPartwayIsAnError(t *testing.T) {
	for name, status := range map[string]int{"forbidden": http.StatusForbidden, "gateway timeout": http.StatusBadGateway} {
		t.Run(name, func(t *testing.T) {
			fake := queuedPulls(t, pullsPerPage+3)
			var served bool
			fake.fail = func(r *http.Request) int {
				if !isGraphQL(r) || !served {
					served = true
					return 0
				}
				return status
			}
			changes, err := fake.forge(t).Changes(t.Context())
			if err == nil || changes != nil {
				t.Fatalf("got %d changes, %v; want an error and none", len(changes), err)
			}
			if len(fake.requests) != 1 {
				t.Fatalf("served %d queries; want 1", len(fake.requests))
			}
		})
	}
}

func TestChangesGraphQLError(t *testing.T) {
	fake := queuedPulls(t, 1)
	fake.queryError = "query failed"
	if _, err := fake.forge(t).Changes(t.Context()); err == nil || !strings.Contains(err.Error(), fake.queryError) {
		t.Fatalf("got %v", err)
	}
}

func TestGraphQLURL(t *testing.T) {
	for base, want := range map[string]string{
		"https://api.github.com":      "https://api.github.com/graphql",
		"https://example.org/api/v3":  "https://example.org/api/graphql",
		"https://example.org/api/v3/": "https://example.org/api/graphql",
	} {
		if got := graphqlURL(base); got != want {
			t.Errorf("graphqlURL(%q) = %q, want %q", base, got, want)
		}
	}
}

func readChecks(t *testing.T, f *Forge, c forge.Change) machine.Readiness {
	t.Helper()
	checks, err := f.Readiness(t.Context(), machine.Member{ID: c.ID, Head: c.Head})
	if err != nil {
		t.Fatal(err)
	}
	return checks.At(c.LabeledAt, c.LabeledAt, time.Minute)
}

func TestReadinessRule(t *testing.T) {
	label := time.Unix(100, 0)
	const within = time.Minute
	for _, tc := range []struct {
		name, status, runs string
		elapsed            time.Duration
		want               machine.CheckState
		reason             string
	}{
		{"failure then skip", "", "FAILURE SKIPPED", 0, machine.Red, "concluded FAILURE"},
		{"skip at deadline", "", "SKIPPED", within, machine.Pending, ""},
		{"skip expired", "", "SKIPPED", within + 1, machine.Red, "has had no run for 1m0s"},
		{"cancel after success", "", "SUCCESS CANCELLED", 2 * within, machine.Ready, ""},
		{"cancel expired", "", "CANCELLED", 2 * within, machine.Red, "has had no run for 1m0s"},
		{"rerun", "", "FAILURE SUCCESS", 0, machine.Ready, ""},
		{"running", "", "SUCCESS IN_PROGRESS", 2 * within, machine.Pending, ""},
		{"queued", "", "QUEUED", 2 * within, machine.Pending, ""},
		{"recent completion", "", "SKIPPED STALE", 2 * within, machine.Pending, ""},
		{"nothing", "", "", 2 * within, machine.Red, "has had no run for 1m0s"},
		{"status alone", "success", "", 0, machine.Ready, ""},
		{"status waiting", "pending", "", 2 * within, machine.Pending, ""},
		{"status failed", "failure", "", 0, machine.Red, "concluded FAILURE"},
		{"both pass", "success", "SUCCESS", 0, machine.Ready, ""},
		{"run fails", "success", "FAILURE", 0, machine.Red, "concluded FAILURE"},
		{"status fails", "error", "SUCCESS", 0, machine.Red, "concluded ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := queuedPulls(t, 1)
			if tc.status != "" {
				fake.statuses["head1"] = []map[string]any{{"context": "lint", "state": tc.status}}
			}
			for i, result := range strings.Fields(tc.runs) {
				run := passing("lint", i+1)
				run["conclusion"] = result
				if result == "QUEUED" || result == "IN_PROGRESS" {
					run["status"] = result
					run["conclusion"] = ""
				}
				if result == "STALE" {
					run["completedAt"] = label.Add(90 * time.Second)
				}
				fake.checkRuns["head1"] = append(fake.checkRuns["head1"], run)
			}
			checks, err := fake.forge(t, "lint").Readiness(t.Context(), machine.Member{ID: 1, Head: "head1"})
			if err != nil {
				t.Fatal(err)
			}
			got := checks.At(label, label.Add(tc.elapsed), within)
			reason := tc.reason
			if reason != "" {
				reason = "required check lint " + reason
			}
			if got.State != tc.want || got.Reason != reason {
				t.Fatalf("got %+v want %v %q", got, tc.want, reason)
			}
		})
	}
}

func TestReadinessBindsNames(t *testing.T) {
	const name = `build "linux" ($arch)`
	fake := queuedPulls(t, 1)
	fake.checkRuns["head1"] = []map[string]any{passing(name, 1), passing("unit", 2)}
	checks, err := fake.forge(t, name, "unit").Readiness(t.Context(), machine.Member{ID: 1, Head: "head1"})
	if err != nil || checks.At(time.Time{}, time.Time{}, time.Minute).State != machine.Ready || len(fake.requests) != 1 || strings.Contains(fake.requests[0].Body["query"].(string), "linux") {
		t.Fatalf("expected one parameterized commit query: %+v, %v", checks, err)
	}
}
