package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/core"
)

const testRepo = "/repos/example/project"

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func testForge(t *testing.T, handler http.HandlerFunc) *Forge {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	f, err := New(ForgeConfig{
		Config:     Config{Repository: "example/project", BaseURL: srv.URL, Token: "test-token", PushToken: "push-token", HTTPClient: srv.Client()},
		BaseBranch: "main", Label: "queue", RequiredChecks: []string{"unit", "lint"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestChanges(t *testing.T) {
	var checks map[string]json.RawMessage
	if err := json.Unmarshal(fixture(t, "checks"), &checks); err != nil {
		t.Fatal(err)
	}
	f := testForge(t, func(w http.ResponseWriter, r *http.Request) {
		expectBearer(t, r, "test-token")
		switch p := strings.TrimPrefix(r.URL.Path, testRepo); {
		case p == "/pulls":
			if r.URL.Query().Get("state") != "open" || r.URL.Query().Get("base") != "main" {
				t.Errorf("unexpected pull filters: %s", r.URL)
			}
			if r.URL.Query().Get("page") == "2" {
				w.Write(fixture(t, "pulls-next"))
			} else {
				w.Header().Set("Link", "<"+testRepo+"/pulls?state=open&base=main&page=2>; rel=\"next\"")
				w.Write(fixture(t, "pulls"))
			}
		case strings.HasSuffix(p, "/timeline"):
			w.Write(fixture(t, "timeline"))
		case strings.HasSuffix(p, "/check-runs"):
			parts := strings.Split(p, "/")
			if data, ok := checks[parts[2]]; ok {
				w.Write(data)
			} else {
				t.Errorf("unexpected check head in %s", p)
			}
		case strings.HasSuffix(p, "/statuses"):
			w.Write(fixture(t, "statuses"))
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	got, err := f.Changes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	labelled := time.Date(2026, 1, 1, 12, 2, 0, 0, time.UTC)
	want := []core.Change{
		{ID: 1, Head: "red", LabelledAt: labelled},
		{ID: 2, Head: "missing", LabelledAt: labelled},
		{ID: 3, Head: "skipped", LabelledAt: labelled, Ready: true},
		{ID: 4, Head: "green", LabelledAt: labelled, Ready: true},
		{ID: 5, Head: "rerun", LabelledAt: labelled, Ready: true},
		{ID: 6, Head: "regressed", LabelledAt: labelled},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("changes = %+v, want %+v", got, want)
	}
}

func TestMergeRefused(t *testing.T) {
	for _, status := range []int{405, 409, 422} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			f := testForge(t, func(w http.ResponseWriter, r *http.Request) {
				expectBearer(t, r, "push-token")
				var input map[string]string
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
				}
				if r.Method != http.MethodPut || r.URL.Path != testRepo+"/pulls/8/merge" ||
					input["sha"] != "tested-head" || input["merge_method"] != "squash" {
					t.Errorf("unexpected merge request %s %s %v", r.Method, r.URL, input)
				}
				w.WriteHeader(status)
				w.Write(fixture(t, "merge-refused"))
			})
			merged, reason, err := f.Merge(t.Context(), 8, "tested-head")
			if err != nil || merged || reason != "Head branch was modified. Review and try the merge again." {
				t.Fatalf("Merge = %t, %q, %v", merged, reason, err)
			}
		})
	}
}

func TestRateLimits(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var requests int
	f := testForge(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != testRepo+"/git/ref/heads/main" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("unexpected base head request %s", r.URL)
		}
		requests++
		switch requests {
		case 1:
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(429)
		case 2:
			w.Header().Set("Retry-After", now.Add(3*time.Second).Format(http.TimeFormat))
			w.WriteHeader(403)
		default:
			fmt.Fprint(w, `{"object":{"sha":"base"}}`)
		}
	})
	var slept []time.Duration
	f.api.now = func() time.Time { return now }
	f.api.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}
	if got, err := f.BaseHead(t.Context()); got != "base" || err != nil {
		t.Fatalf("BaseHead = %q, %v", got, err)
	}
	if !reflect.DeepEqual(slept, []time.Duration{2 * time.Second, 3 * time.Second}) {
		t.Fatalf("retry delays = %v", slept)
	}
}

func TestIssueWritesRepeat(t *testing.T) {
	var issue string
	comments := map[string][]string{}
	hasLabel := true
	f := testForge(t, func(w http.ResponseWriter, r *http.Request) {
		expectBearer(t, r, "test-token")
		write := func(v any) {
			if err := json.NewEncoder(w).Encode(v); err != nil {
				t.Error(err)
			}
		}
		switch path := strings.TrimPrefix(r.URL.Path, testRepo); {
		case path == "/issues" && r.Method == "GET":
			list := []map[string]any{
				{"number": 22, "title": "Flake report", "pull_request": map[string]string{"url": "pull"}},
				{"number": 23, "title": "Flake report (old)"},
			}
			if issue != "" {
				list = append(list, map[string]any{"number": 24, "title": "Flake report", "body": issue})
			}
			write(list)
		case path == "/issues" && r.Method == "POST":
			var in struct {
				Title  string
				Body   string
				Labels []string
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
			}
			if issue != "" || in.Title != "Flake report" || !reflect.DeepEqual(in.Labels, []string{"flake"}) {
				t.Errorf("unexpected issue creation: %+v", in)
			}
			issue = in.Body
			w.WriteHeader(201)
		case strings.HasSuffix(path, "/comments") && r.Method == "GET":
			var entries []map[string]string
			for _, body := range comments[path] {
				entries = append(entries, map[string]string{"body": body})
			}
			write(entries)
		case strings.HasSuffix(path, "/comments") && r.Method == "POST":
			var in map[string]string
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
			}
			comments[path] = append(comments[path], in["body"])
			w.WriteHeader(201)
		case path == "/issues/10/labels/queue" && r.Method == "DELETE":
			if !hasLabel {
				http.NotFound(w, r)
				return
			}
			hasLabel = false
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	for range 2 {
		if err := f.FileIssue(t.Context(), "Flake report", "First failure", []string{"flake"}); err != nil {
			t.Fatal(err)
		}
		if err := f.FileIssue(t.Context(), "Flake report", "Second failure", []string{"flake"}); err != nil {
			t.Fatal(err)
		}
		if err := f.Eject(t.Context(), 10, "Merge conflict"); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string][]string{
		"/issues/24/comments": {"Second failure"},
		"/issues/10/comments": {"Merge conflict"},
	}
	if issue != "First failure" || hasLabel || !reflect.DeepEqual(comments, want) {
		t.Fatalf("issue = %q, label = %t, comments = %v", issue, hasLabel, comments)
	}
}

func TestEjectCommentsOnlyAfterRemovingLabel(t *testing.T) {
	var requests []string
	f := testForge(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch len(requests) {
		case 1:
			w.WriteHeader(http.StatusNoContent)
		case 2:
			w.WriteHeader(http.StatusCreated)
		case 3:
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
	})
	for range 2 {
		if err := f.Eject(t.Context(), 8, "Merge conflict"); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"DELETE " + testRepo + "/issues/8/labels/queue",
		"POST " + testRepo + "/issues/8/comments",
		"DELETE " + testRepo + "/issues/8/labels/queue",
	}
	if !reflect.DeepEqual(requests, want) {
		t.Fatalf("requests = %v, want %v", requests, want)
	}
}

func expectBearer(t *testing.T, r *http.Request, token string) {
	t.Helper()
	if got := r.Header.Get("Authorization"); got != "Bearer "+token {
		t.Errorf("%s %s Authorization = %q, want Bearer %s", r.Method, r.URL.Path, got, token)
	}
}

func TestPushTokenDefaultsToForgeToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expectBearer(t, r, "single-token")
		if r.Method != http.MethodPost || r.URL.Path != testRepo+"/git/refs" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	client, err := NewClient(Config{Repository: "example/project", BaseURL: srv.URL, Token: "single-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CreateBranch(t.Context(), "mq/batch-example", "commit"); err != nil {
		t.Fatal(err)
	}
}

func TestFileIssueWithoutLabelsOmitsTheField(t *testing.T) {
	var body map[string]json.RawMessage
	f := testForge(t, func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, testRepo)
		switch {
		case path == "/issues" && r.Method == "GET":
			_, _ = w.Write([]byte("[]"))
		case path == "/issues" && r.Method == "POST":
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			w.WriteHeader(201)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
	})
	if err := f.FileIssue(t.Context(), "Merge queue: tests fail on base abc", "Replay reproduced it", nil); err != nil {
		t.Fatal(err)
	}
	// GitHub answers 422 to "labels": null.
	if _, ok := body["labels"]; ok {
		t.Fatalf("issue body carries labels: %s", body["labels"])
	}
}
