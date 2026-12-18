package actions

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The fake serves the Actions endpoints the adapter uses. Runs, jobs and workflows are the
// objects in testdata (copied from real API responses) with the test's fields overridden.

const repoPath = "/repos/example/project"

type fakeRun map[string]any

type request struct {
	Method string
	Path   string
	Query  string
	Body   map[string]any
}

type fake struct {
	t         *testing.T
	mu        sync.Mutex
	runs      []fakeRun
	jobs      map[int64][]map[string]any
	workflows []map[string]any
	requests  []request
	nextID    int64
	// runName is the title a dispatched replay run gets: the workflow's run-name.
	runName    func(inputs map[string]any) string
	firstTitle string
	// fail, when set, answers a request before the fake serves it: a status above 0 is sent
	// as an error, -1 drops the connection, and 0 lets the fake serve the request.
	fail func(r *http.Request) int
	srv  *httptest.Server
}

func template(t *testing.T, file, list string) map[string]any {
	t.Helper()
	data, err := os.ReadFile("testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var page map[string]json.RawMessage
	var items []map[string]any
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(page[list], &items); err != nil || len(items) == 0 {
		t.Fatalf("%s: %v", file, err)
	}
	return items[0]
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, jobs: map[int64][]map[string]any{}, nextID: 9000,
		runName: func(inputs map[string]any) string { return "mq replay " + fmt.Sprint(inputs["head"]) }}
	for i, name := range []string{"CI", "Lint", "E2E", "mq-replay", "mq-tick"} {
		w := maps.Clone(template(t, "workflows.json", "workflows"))
		w["id"], w["name"] = 100+i, name
		w["path"] = ".github/workflows/" + strings.ToLower(name) + ".yml"
		f.workflows = append(f.workflows, w)
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) adapter(required ...string) *Actions {
	a, err := New(Config{
		Repository: "example/project", BaseBranch: "main", Required: required,
		ReplayWorkflow: ".github/workflows/mq-replay.yml", TickWorkflow: ".github/workflows/mq-tick.yml",
		BaseURL: f.srv.URL, Token: "test-token", HTTPClient: f.srv.Client(),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

// addRun adds a run of the named workflow. created orders runs: a larger value is newer.
func (f *fake) addRun(id int64, workflow, branch, head, status, conclusion string, created int, extra ...any) fakeRun {
	r := f.newRun(id, workflow, branch, head, status, conclusion, created, extra...)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, r)
	return r
}

func (f *fake) newRun(id int64, workflow, branch, head, status, conclusion string, created int, extra ...any) fakeRun {
	r := fakeRun(maps.Clone(template(f.t, "runs.json", "workflow_runs")))
	r["id"], r["name"], r["head_branch"], r["head_sha"] = id, workflow, branch, head
	r["path"] = ".github/workflows/" + strings.ToLower(workflow) + ".yml"
	r["status"], r["conclusion"] = status, nil
	if conclusion != "" {
		r["conclusion"] = conclusion
	}
	r["event"], r["display_title"], r["run_attempt"] = "push", "Example change", 1
	r["html_url"] = fmt.Sprintf("https://github.com/example/project/actions/runs/%d", id)
	r["created_at"] = time.Date(2026, 1, 1, 0, created, 0, 0, time.UTC).Format(time.RFC3339)
	for i := 0; i+1 < len(extra); i += 2 {
		r[extra[i].(string)] = extra[i+1]
	}
	return r
}

// addJob adds a job of the latest execution of run.
func (f *fake) addJob(run int64, name, conclusion string, attempt int) {
	j := maps.Clone(template(f.t, "jobs.json", "jobs"))
	j["id"], j["run_id"], j["name"], j["run_attempt"] = run*10+int64(len(f.jobs[run])), run, name, attempt
	j["status"], j["conclusion"] = "completed", conclusion
	f.jobs[run] = append(f.jobs[run], j)
}

func (f *fake) dispatches() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []request
	for _, r := range f.requests {
		if strings.HasSuffix(r.Path, "/dispatches") {
			out = append(out, r)
		}
	}
	return out
}

func (f *fake) cancels() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.requests {
		if strings.HasSuffix(r.Path, "/cancel") {
			out = append(out, path.Base(path.Dir(r.Path)))
		}
	}
	return out
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
		http.Error(w, "missing token", http.StatusUnauthorized)
		return
	}
	req := request{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery}
	if body, _ := io.ReadAll(r.Body); len(body) > 0 {
		if err := json.Unmarshal(body, &req.Body); err != nil {
			f.t.Errorf("%s %s: body is not JSON: %s", r.Method, r.URL.Path, body)
		}
	}
	f.requests = append(f.requests, req)
	if f.fail != nil {
		switch status := f.fail(r); {
		case status > 0:
			http.Error(w, `{"message":"injected"}`, status)
			return
		case status < 0:
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				f.t.Fatal(err)
			}
			conn.Close()
			return
		}
	}
	rest, ok := strings.CutPrefix(r.URL.Path, repoPath+"/actions/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(rest, "/")
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && rest == "runs":
		f.page(w, r, "workflow_runs", f.filter(func(run fakeRun) bool { return run["head_sha"] == q.Get("head_sha") }))
	case r.Method == http.MethodGet && rest == "workflows":
		f.page(w, r, "workflows", anys(f.workflows))
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "workflows" && parts[2] == "runs":
		file := parts[1]
		f.page(w, r, "workflow_runs", f.filter(func(run fakeRun) bool {
			return path.Base(run["path"].(string)) == file &&
				(q.Get("event") == "" || run["event"] == q.Get("event")) &&
				(q.Get("branch") == "" || run["head_branch"] == q.Get("branch"))
		}))
	case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "workflows" && parts[2] == "dispatches":
		f.dispatch(w, parts[1], req.Body)
	case len(parts) >= 2 && parts[0] == "runs":
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		i := slices.IndexFunc(f.runs, func(run fakeRun) bool { return toInt(run["id"]) == id })
		if i < 0 {
			http.NotFound(w, r)
			return
		}
		switch {
		case r.Method == http.MethodGet && len(parts) == 2:
			if f.firstTitle != "" {
				run := maps.Clone(f.runs[i])
				run["display_title"], f.firstTitle = f.firstTitle, ""
				json.NewEncoder(w).Encode(run)
				return
			}
			json.NewEncoder(w).Encode(f.runs[i])
		case r.Method == http.MethodGet && len(parts) == 3 && parts[2] == "jobs":
			if q.Get("filter") != "latest" {
				f.t.Errorf("jobs listed without filter=latest: %s", r.URL)
			}
			f.page(w, r, "jobs", anys(f.jobs[id]))
		case r.Method == http.MethodPost && len(parts) == 3 && parts[2] == "cancel":
			if f.runs[i]["status"] == "completed" {
				http.Error(w, `{"message":"Cannot cancel a workflow run that is completed."}`, http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		default:
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

func (f *fake) dispatch(w http.ResponseWriter, workflow string, body map[string]any) {
	i := slices.IndexFunc(f.workflows, func(wf map[string]any) bool {
		return fmt.Sprint(wf["id"]) == workflow || path.Base(wf["path"].(string)) == workflow
	})
	if i < 0 {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		return
	}
	if _, ok := body["ref"].(string); !ok {
		http.Error(w, `{"message":"ref is required"}`, http.StatusUnprocessableEntity)
		return
	}
	if body["return_run_details"] != true {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	f.nextID++
	inputs, _ := body["inputs"].(map[string]any)
	run := f.newRun(f.nextID, f.workflows[i]["name"].(string), body["ref"].(string), strings.Repeat("e", 40), "queued", "", 50,
		"event", "workflow_dispatch", "display_title", f.runName(inputs))
	f.runs = append(f.runs, run)
	json.NewEncoder(w).Encode(map[string]any{
		"workflow_run_id": run["id"],
		"run_url":         fmt.Sprintf("https://api.github.com/repos/example/project/actions/runs/%d", f.nextID),
		"html_url":        run["html_url"],
	})
}

func (f *fake) filter(keep func(fakeRun) bool) []any {
	var out []fakeRun
	for _, run := range f.runs {
		if keep(run) {
			out = append(out, run)
		}
	}
	// GitHub lists runs newest first.
	slices.SortStableFunc(out, func(a, b fakeRun) int { return strings.Compare(b["created_at"].(string), a["created_at"].(string)) })
	return anys(out)
}

// page serves items two per page, linking the next page as GitHub does.
func (f *fake) page(w http.ResponseWriter, r *http.Request, list string, items []any) {
	const size = 2
	n, _ := strconv.Atoi(r.URL.Query().Get("page"))
	n = max(n, 1)
	start, end := min((n-1)*size, len(items)), min(n*size, len(items))
	if end < len(items) {
		next := *r.URL
		q := next.Query()
		q.Set("page", strconv.Itoa(n+1))
		next.RawQuery = q.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<%s%s>; rel="next"`, f.srv.URL, next.RequestURI()))
	}
	json.NewEncoder(w).Encode(map[string]any{"total_count": len(items), list: append([]any{}, items[start:end]...)})
}

func anys[T any](items []T) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}

func toInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return -1
}
