package gitlab

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/millstonehq/mergequeue/internal/gitlabclient/testutil"
)

const (
	testToken = "test-only"
	apiPrefix = "/api/v4/projects/group%2Fapp"
)

type reply struct {
	status int
	body   any
	header map[string]string
}

// fakeGitLab answers "METHOD /path[?page=N]" from a table and records every request.
type fakeGitLab struct {
	*httptest.Server
	mu      sync.Mutex
	replies map[string][]reply // the last one repeats
	calls   []string
	bodies  map[string]map[string]any
}

func newFake(t *testing.T) *fakeGitLab {
	h := &fakeGitLab{replies: map[string][]reply{}, bodies: map[string]map[string]any{}}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.Header.Get("PRIVATE-TOKEN") != testToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := testutil.Validate(r); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		key := r.Method + " " + strings.TrimPrefix(r.URL.EscapedPath(), apiPrefix)
		if page := r.URL.Query().Get("page"); page != "" && page != "1" {
			key += "?page=" + page
		}
		h.calls = append(h.calls, key)
		var body map[string]any
		if decodeBody(r, &body) == nil {
			h.bodies[key] = body
		}
		queue := h.replies[key]
		if len(queue) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		next := queue[0]
		if len(queue) > 1 {
			h.replies[key] = queue[1:]
		}
		for k, v := range next.header {
			w.Header().Set(k, v)
		}
		if next.status != 0 {
			w.WriteHeader(next.status)
		}
		if current, ok := next.body.(func() any); ok {
			next.body = current()
		}
		json.NewEncoder(w).Encode(next.body)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *fakeGitLab) on(key string, replies ...reply) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.replies[key] = replies
}

func (h *fakeGitLab) set(key string, body any) { h.on(key, reply{body: body}) }

func (h *fakeGitLab) count(key string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.calls {
		if c == key {
			n++
		}
	}
	return n
}

// restForge is a Forge for tests that make no git call: its clone directory looks
// initialised already, so no git process starts.
func restForge(t *testing.T, h *fakeGitLab, edit ...func(*Config)) *Forge {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{BaseURL: h.URL, Project: "group/app", BaseBranch: "main", Label: "queue",
		RequiredJobs: []string{"lint", "child"}, Token: testToken, PushToken: testToken, Dir: dir}
	for _, e := range edit {
		e(&cfg)
	}
	f, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func decodeBody(r *http.Request, body *map[string]any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	return decoder.Decode(body)
}

func removedQueueLabel(body map[string]any) bool {
	labels, ok := body["remove_labels"].([]any)
	return ok && len(labels) == 1 && labels[0] == "queue"
}

func TestFakeRejectsInvalidStatusParameters(t *testing.T) {
	h := newFake(t)
	path := "/statuses/" + head
	h.set("POST "+path, object{})
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"state":"failed","pipeline_id":9}`, http.StatusOK},
		{`{"state":"failed","pipeline_id":"9"}`, http.StatusBadRequest},
		{`{"state":"failed","pipelineID":9}`, http.StatusBadRequest},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.URL+apiPrefix+path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("PRIVATE-TOKEN", testToken)
		res, err := h.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.want {
			t.Errorf("%s: HTTP %d, want %d", tc.body, res.StatusCode, tc.want)
		}
	}
	if got := h.count("POST " + path); got != 1 {
		t.Errorf("%d requests reached the fixture, want 1", got)
	}
}
