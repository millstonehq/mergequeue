package gitlabci

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/millstonehq/mergequeue/internal/gitlabclient/testutil"
)

const projectPath = "/api/v4/projects/group%2Fsubgroup%2Fapp"

// tickProjectPath is the project that runs the tick. It accepts only pipeline creation.
const tickProjectPath = "/api/v4/projects/group%2Fticks"

type object map[string]any

// fake serves GitLab's project endpoints. A created pipeline is visible on the next GET.
type fake struct {
	t *testing.T
	*httptest.Server
	mu        sync.Mutex
	pipelines []object
	jobs      map[int][]object
	posts     []string
	variables []map[string]string
	ticks     []string // "<ref> MQ_TICK=<value>" for each pipeline created in the tick project
	failOnce  string
	cutShort  string
	wrongName bool
	omitName  bool
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, jobs: map[int][]object{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fake) config(required ...string) Config {
	return Config{
		BaseURL: f.URL, HTTPClient: f.Client(), Project: "group/subgroup/app",
		BaseBranch: "main", TickMarker: "tick-queue", Token: "test-only", Required: required,
	}
}

func (f *fake) adapter(required ...string) *GitLabCI {
	f.t.Helper()
	g, err := New(f.config(required...))
	if err != nil {
		f.t.Fatal(err)
	}
	return g
}

func (f *fake) addPipeline(id int, ref, sha, status, source, name string) object {
	p := object{"id": id, "ref": ref, "sha": sha, "status": status, "source": source,
		"name": name, "web_url": fmt.Sprintf("https://example.test/pipelines/%d", id)}
	f.pipelines = append(f.pipelines, p)
	return p
}

func (f *fake) addJob(pipeline, id int, name, status string) object {
	j := object{"id": id, "name": name, "status": status}
	f.jobs[pipeline] = append(f.jobs[pipeline], j)
	return j
}

func (f *fake) writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posts)
}

func (f *fake) inputs() map[string]string {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.variables) != 1 {
		f.t.Fatalf("got %d pipeline creates, want 1", len(f.variables))
	}
	return maps.Clone(f.variables[0])
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("PRIVATE-TOKEN") != "test-only" {
		http.Error(w, "missing credentials", http.StatusUnauthorized)
		return
	}
	if err := testutil.Validate(r); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if r.URL.EscapedPath() == tickProjectPath+"/pipeline" && r.Method == http.MethodPost {
		var body struct {
			Ref       string
			Variables []struct{ Key, Value string }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Variables) != 1 || body.Variables[0].Key != "MQ_TICK" {
			f.t.Errorf("invalid tick pipeline: %+v, %v", body, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.ticks = append(f.ticks, body.Ref+" MQ_TICK="+body.Variables[0].Value)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(object{"id": 1, "ref": body.Ref, "status": "created"})
		return
	}
	path, ok := strings.CutPrefix(r.URL.EscapedPath(), projectPath)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodPost {
		f.posts = append(f.posts, path)
	}
	if path == f.failOnce {
		f.failOnce = ""
		http.Error(w, "request failed for "+r.Header.Get("PRIVATE-TOKEN"), http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && path == "/pipelines":
		if q.Get("sha") == "" && (q.Get("ref") != "main" || q.Get("source") != "api") {
			f.t.Errorf("unscoped pipeline query %v", q)
		}
		var found []object
		for _, p := range f.pipelines {
			match := true
			for _, k := range []string{"sha", "ref", "source", "name"} {
				if q.Get(k) != "" && q.Get(k) != p[k] {
					match = false
				}
			}
			if match {
				found = append(found, p)
			}
		}
		f.page(w, r, path, found)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "pipelines" && parts[2] == "jobs":
		if q.Get("include_retried") != "true" {
			f.t.Error("jobs query omitted include_retried=true")
		}
		id, _ := strconv.Atoi(parts[1])
		f.page(w, r, path, f.jobs[id])
	case r.Method == http.MethodPost && path == "/pipeline":
		var body struct {
			Ref       string
			Variables []struct{ Key, Value string }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Ref != "main" || r.Header.Get("Content-Type") != "application/json" {
			f.t.Errorf("invalid pipeline dispatch to %q: %v", body.Ref, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		vars := map[string]string{}
		for _, v := range body.Variables {
			vars[v.Key] = v.Value
		}
		f.variables = append(f.variables, vars)
		name := vars["MQ_REPLAY_NAME"]
		if f.wrongName {
			name = "default"
		}
		p := f.addPipeline(9000+len(f.variables), body.Ref, other, "pending", "api", name)
		if f.omitName {
			p = maps.Clone(p)
			delete(p, "name")
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(p)
	case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "pipelines" && parts[2] == "cancel":
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(object{"status": "canceled"})
	default:
		http.NotFound(w, r)
	}
}

// Two records per page make even a short history exercise pagination.
func (f *fake) page(w http.ResponseWriter, r *http.Request, path string, items []object) {
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 || r.URL.Query().Get("per_page") == "" {
		http.Error(w, "missing page", http.StatusBadRequest)
		return
	}
	items = slices.Clone(items)
	slices.SortFunc(items, func(a, b object) int { return b["id"].(int) - a["id"].(int) })
	start, end := min(2*(page-1), len(items)), min(2*page, len(items))
	w.Header().Set("X-Total", strconv.Itoa(len(items)))
	w.Header().Set("X-Total-Pages", strconv.Itoa((len(items)+1)/2))
	w.Header().Set("X-Page", strconv.Itoa(page))
	if end < len(items) && f.cutShort != path {
		w.Header().Set("X-Next-Page", strconv.Itoa(page+1))
	}
	json.NewEncoder(w).Encode(append([]object{}, items[start:end]...))
}
