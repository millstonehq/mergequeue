package gitlab

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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
	bodies  map[string]map[string]string
}

func newFake(t *testing.T) *fakeGitLab {
	h := &fakeGitLab{replies: map[string][]reply{}, bodies: map[string]map[string]string{}}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.Header.Get("PRIVATE-TOKEN") != testToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		key := r.Method + " " + strings.TrimPrefix(r.URL.EscapedPath(), apiPrefix)
		if page := r.URL.Query().Get("page"); page != "" && page != "1" {
			key += "?page=" + page
		}
		h.calls = append(h.calls, key)
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) == nil {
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
	f.api.Sleep = func(context.Context, time.Duration) error { return nil }
	return f
}

func recordSleep(into *[]time.Duration) func(context.Context, time.Duration) error {
	return func(_ context.Context, d time.Duration) error {
		*into = append(*into, d)
		return nil
	}
}
