package github

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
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
				if c.ID != n-i || !c.Ready {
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

func TestChangesTruncation(t *testing.T) {
	fake := queuedPulls(t, 5)
	for _, p := range fake.pulls {
		fake.checkRuns[p.Head] = []map[string]any{passing("lint", 1)}
	}
	fake.suiteCount["head1"] = suitesPerHead + 1
	for i := range runsPerName {
		fake.checkRuns["head2"] = append(fake.checkRuns["head2"], passing("lint", i+2))
	}
	// PR 3's queue label is older than every label event read; PR 5's newest one is read.
	for i := range labelEventsSeen {
		fake.pulls[3].Events = append(fake.pulls[3].Events, labeled("other", time.Unix(int64(i+4), 0)))
		fake.pulls[5].Events = append(fake.pulls[5].Events, labeled("queue", time.Unix(int64(i+6), 0)))
	}
	changes, err := fake.forge(t, "lint").Changes(t.Context())
	if err != nil || len(changes) != 5 {
		t.Fatalf("changes = %+v, %v", changes, err)
	}
	for _, c := range changes {
		if c.Ready != (c.ID == 4 || c.ID == 5) || c.FailedCheck != "" {
			t.Errorf("unexpected readiness %+v", c)
		}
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
	changes, err := fake.forge(t, "lint", "unit").Changes(t.Context())
	if err != nil || len(changes) != 2 {
		t.Fatalf("changes = %+v, %v", changes, err)
	}
	if c := changes[0]; c.Ready || c.FailedCheck != "lint: timed_out" {
		t.Errorf("newest run and failure order: %+v", c)
	}
	want := forge.Status{State: "pending", Description: "testing", URL: "https://example.org/build"}
	if c := changes[1]; c.Ready || c.FailedCheck != "lint: failure" || c.QueueStatus != want {
		t.Errorf("status: %+v", c)
	}
}

// GitHub refuses a query that would use too many resources, at a size it does not publish.
// A refused page is read again at half the size.
func TestChangesHalvesARefusedPage(t *testing.T) {
	n := pullsPerPage + 3
	fake := queuedPulls(t, n)
	fake.refuseAbove = 7
	changes, err := fake.forge(t).Changes(t.Context())
	if err != nil || len(changes) != n {
		t.Fatalf("got %d changes, %v", len(changes), err)
	}
	for i, c := range changes {
		if c.ID != n-i || !c.Ready {
			t.Fatalf("change %d = %+v", i, c)
		}
	}
	var sizes []any
	for _, r := range fake.requests {
		sizes = append(sizes, r.Body["variables"].(map[string]any)["first"])
	}
	if fmt.Sprint(sizes) != "[50 25 12 6 6 6 6 6 6 6 6 6]" {
		t.Fatalf("page sizes %v", sizes)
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
