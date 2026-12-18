package github

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
)

// failing makes fake answer the requests that match with statuses, one per request in
// order, and serve them once statuses run out. It returns the count of matching requests.
func failing(fake *fakeGitHub, match func(*http.Request) bool, statuses ...int) *atomic.Int32 {
	var n atomic.Int32
	fake.fail = func(r *http.Request) int {
		if !match(r) {
			return 0
		}
		if i := int(n.Add(1)) - 1; i < len(statuses) {
			return statuses[i]
		}
		return 0
	}
	return &n
}

func isRefRead(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/git/ref/heads/main")
}

func isGraphQL(r *http.Request) bool { return r.URL.Path == "/graphql" }

func mainRepo(t *testing.T) *fakeGitHub {
	fake := newFake(t)
	fake.refs["heads/main"] = "abc"
	return fake
}

func checkPauses(t *testing.T, fake *fakeGitHub, want ...time.Duration) {
	t.Helper()
	if !reflect.DeepEqual(fake.pause, want) {
		t.Fatalf("pauses %v; want %v", fake.pause, want)
	}
}

func TestForgeReadRetriedAfter5xx(t *testing.T) {
	fake := mainRepo(t)
	calls := failing(fake, isRefRead, http.StatusBadGateway)
	if sha, err := fake.forge(t).Main(t.Context()); err != nil || sha != "abc" {
		t.Fatalf("Main = %q, %v", sha, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("%d reads; want 2", calls.Load())
	}
	checkPauses(t, fake, time.Second)
}

func TestForgeReadRetriedAfterTransportError(t *testing.T) {
	fake := mainRepo(t)
	calls := failing(fake, isRefRead, -1, -1)
	// Without keep-alives net/http never resends a request itself, so every resend is the
	// forge's.
	f, err := newForge(ForgeConfig{Repository: "example/project", BaseBranch: "main", Label: "queue",
		BaseURL: fake.srv.URL, Token: forgeToken, PushToken: pushToken,
		HTTPClient: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}}, fake.wait)
	if err != nil {
		t.Fatal(err)
	}
	if sha, err := f.Main(t.Context()); err != nil || sha != "abc" {
		t.Fatalf("Main = %q, %v", sha, err)
	}
	if calls.Load() != readAttempts {
		t.Fatalf("%d reads; want %d", calls.Load(), readAttempts)
	}
	checkPauses(t, fake, time.Second, 2*time.Second)
}

func TestForgeReadGivesUpAfterThreeAttempts(t *testing.T) {
	fake := mainRepo(t)
	calls := failing(fake, isRefRead, http.StatusServiceUnavailable, http.StatusServiceUnavailable,
		http.StatusServiceUnavailable, http.StatusServiceUnavailable)
	if _, err := fake.forge(t).Main(t.Context()); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("Main error = %v; want a 503", err)
	}
	if calls.Load() != readAttempts {
		t.Fatalf("%d reads; want %d", calls.Load(), readAttempts)
	}
	checkPauses(t, fake, time.Second, 2*time.Second)
}

func TestForgeReadStopsOnCancelledContext(t *testing.T) {
	fake := mainRepo(t)
	calls := failing(fake, isRefRead, http.StatusServiceUnavailable, http.StatusServiceUnavailable)
	ctx, cancel := context.WithCancel(t.Context())
	f, err := newForge(fake.forge(t).cfg, func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Main(ctx); err == nil {
		t.Fatal("Main succeeded after its context was cancelled")
	}
	if calls.Load() != 1 {
		t.Fatalf("%d reads; want 1", calls.Load())
	}
}

func TestForgeReadNotRetriedAfter4xx(t *testing.T) {
	fake := mainRepo(t)
	calls := failing(fake, isRefRead, http.StatusUnprocessableEntity)
	if _, err := fake.forge(t).Main(t.Context()); err == nil {
		t.Fatal("Main succeeded after a 422")
	}
	if calls.Load() != 1 {
		t.Fatalf("%d reads; want 1", calls.Load())
	}
	checkPauses(t, fake)
}

func TestForgeWriteNotRetriedAfter5xx(t *testing.T) {
	fake := mainRepo(t)
	calls := failing(fake, func(r *http.Request) bool { return r.Method == http.MethodPost }, http.StatusServiceUnavailable)
	if err := fake.forge(t).SetStatus(t.Context(), "abc", forge.Status{State: forge.StatusPending}); err == nil {
		t.Fatal("SetStatus succeeded after a 503")
	}
	if calls.Load() != 1 {
		t.Fatalf("%d status writes; want 1", calls.Load())
	}
	checkPauses(t, fake)
}

func TestForgeGraphQLQueryRetriedAfter5xx(t *testing.T) {
	fake := mainRepo(t)
	calls := failing(fake, isGraphQL, http.StatusServiceUnavailable)
	if _, err := fake.forge(t).Changes(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("%d queries; want 2", calls.Load())
	}
	checkPauses(t, fake, time.Second)
}

// A GraphQL 502 means the query ran too long, so Changes asks for a smaller page instead.
func TestForgeGraphQLTimeoutHalvesThePage(t *testing.T) {
	fake := mainRepo(t)
	calls := failing(fake, isGraphQL, http.StatusBadGateway)
	if _, err := fake.forge(t).Changes(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("%d queries; want 2", calls.Load())
	}
	checkPauses(t, fake)
	if first := fake.requests[len(fake.requests)-1].Body["variables"].(map[string]any)["first"]; first != float64(pullsPerPage/2) {
		t.Fatalf("second query asked for %v pull requests; want %d", first, pullsPerPage/2)
	}
}

func TestForgeGraphQLMutationNotRetried(t *testing.T) {
	fake := mainRepo(t)
	calls := failing(fake, isGraphQL, http.StatusServiceUnavailable)
	body, _ := json.Marshal(changesQuery{
		Query:     `mutation Star($id: ID!) { addStar(input: {starrableId: $id}) { clientMutationId } }`,
		Variables: map[string]any{"id": "R_1"},
	})
	f := fake.forge(t)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, graphqlURL(f.cfg.BaseURL), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := f.api.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || calls.Load() != 1 {
		t.Fatalf("mutation got %s after %d requests; want 503 after 1", resp.Status, calls.Load())
	}
	checkPauses(t, fake)
}

func TestGraphQLQueryDecidedFromTheDocument(t *testing.T) {
	for query, want := range map[string]bool{
		`query Q { viewer { login } }`:                           true,
		`{ viewer { login } }`:                                   true,
		`mutation M { addStar(input: {}) { clientMutationId } }`: false,
		`query Q { viewer { login } } mutation M { x }`:          false,
		`subscription S { x }`:                                   false,
		`not graphql`:                                            false,
	} {
		body, _ := json.Marshal(map[string]string{"query": query})
		req, _ := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", bytes.NewReader(body))
		if got := graphqlQuery(req); got != want {
			t.Errorf("graphqlQuery(%q) = %v; want %v", query, got, want)
		}
	}
}
