package actions

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/core"
	"github.com/millstonehq/mergequeue/internal/forge/github"
)

const repo = "/repos/example/project"

var batch = &core.Batch{Key: "batch-key", Branch: "mq/batch-example", Members: []core.Member{{Commit: "batch-head"}}}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func serve(t *testing.T, workflows []string, handler http.HandlerFunc) *Actions {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Config:         github.Config{BaseURL: srv.URL, Repository: "example/project", Token: "forge-token", PushToken: "push-token", HTTPClient: srv.Client()},
		BatchWorkflows: workflows, ReplayWorkflow: ".github/workflows/replay.yml",
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestBatchRun(t *testing.T) {
	var variants map[string]json.RawMessage
	if err := json.Unmarshal(fixture(t, "runs-second"), &variants); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name    string
		state   core.RunState
		passed  bool
		pending bool
	}{
		{"running", core.RunRunning, false, false},
		{"failed", core.RunDone, false, false},
		{"passed", core.RunDone, true, false},
		{"skipped", core.RunDone, true, false},
		{"rerun-running", core.RunQueued, false, true},
		{"rerun-after-completion", core.RunDone, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := serve(t, nil, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case repo + "/actions/runs":
					if r.URL.Query().Get("head_sha") != "batch-head" {
						t.Errorf("unexpected head in %s", r.URL)
					}
					if r.URL.Query().Get("page") == "2" {
						w.Write(variants[tt.name])
					} else {
						w.Header().Set("Link", "<?head_sha=batch-head&page=2>; rel=\"next\"")
						w.Write(fixture(t, "runs-first"))
					}
				case repo + "/actions/runs/100/jobs":
					if tt.name == "rerun-after-completion" {
						w.Write(fixture(t, "queued-jobs"))
					} else {
						w.Write(fixture(t, "jobs"))
					}
				case repo + "/actions/runs/200/jobs":
					w.Write(fixture(t, "jobs"))
				default:
					t.Errorf("unexpected request %s", r.URL)
					http.NotFound(w, r)
				}
			})
			run, err := a.BatchRun(t.Context(), batch)
			if err != nil {
				t.Fatal(err)
			}
			if run.ID != "100,200" || run.State != tt.state || run.Passed != tt.passed || run.RerunsPending != tt.pending {
				t.Fatalf("BatchRun = %+v", run)
			}
			started := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			if !run.StartedAt.Equal(started) {
				t.Fatalf("StartedAt = %s, want %s", run.StartedAt, started)
			}
			if tt.passed && !run.FinishedAt.Equal(started.Add(6*time.Minute)) {
				t.Fatalf("FinishedAt = %s", run.FinishedAt)
			}
		})
	}
}

func TestDispatchAndReplay(t *testing.T) {
	postCount := map[string]int{}
	a := serve(t, []string{".github/workflows/ci.yml"}, func(w http.ResponseWriter, r *http.Request) {
		endpoint := strings.TrimPrefix(r.URL.Path, repo+"/actions/workflows/")
		workflow, operation, _ := strings.Cut(endpoint, "/")
		switch {
		case r.Method == "GET" && operation == "runs":
			switch {
			case postCount[workflow] == 0:
				fmt.Fprint(w, `{"workflow_runs":[]}`)
			case workflow == "replay.yml":
				w.Write(fixture(t, "replay-run"))
			case workflow == "ci.yml":
				w.Write(fixture(t, "runs-first"))
			default:
				t.Errorf("unknown workflow %q", workflow)
			}
		case r.Method == "POST" && operation == "dispatches":
			var in struct {
				Ref    string
				Inputs map[string]string
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
			}
			if in.Ref != batch.Branch {
				t.Errorf("dispatch ref = %s", in.Ref)
			}
			if workflow == "replay.yml" && (in.Inputs["batch_key"] != "batch-key" || in.Inputs["run_ids"] != "100,200") {
				t.Errorf("replay inputs = %v", in.Inputs)
			}
			if workflow == "ci.yml" && len(in.Inputs) > 0 {
				t.Errorf("batch inputs = %v", in.Inputs)
			}
			postCount[workflow]++
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "GET" && r.URL.Path == repo+"/actions/runs/300/jobs":
			w.Write(fixture(t, "jobs"))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	failed := &core.Run{ID: "100,200"}
	for range 2 {
		if err := a.StartBatch(t.Context(), batch); err != nil {
			t.Fatal(err)
		}
		if err := a.StartReplay(t.Context(), batch, failed); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(postCount, map[string]int{"ci.yml": 1, "replay.yml": 1}) {
		t.Fatalf("dispatch counts = %v", postCount)
	}
	run, err := a.ReplayRun(t.Context(), batch, failed)
	if err != nil || run == nil || run.ID != "300" || !run.Passed {
		t.Fatalf("ReplayRun = %+v, %v", run, err)
	}
}

func TestJobsAndDurations(t *testing.T) {
	a := serve(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case repo + "/actions/runs/100":
			w.Write(fixture(t, "workflow-run"))
		case repo + "/actions/runs/100/jobs":
			if r.URL.Query().Get("filter") != "latest" {
				t.Errorf("unexpected job filter in %s", r.URL)
			}
			w.Write(fixture(t, "jobs-final"))
		case repo + "/actions/runs":
			w.Write(fixture(t, "recent"))
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	if err := a.StartBatch(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	jobs, err := a.Jobs(t.Context(), &core.Run{ID: "100"})
	want := []ci.Job{{ID: "902", Workflow: "Tests", WorkflowRef: ".github/workflows/ci.yml", RunID: "100", Attempt: 3, Name: "integration"}}
	if err != nil || !reflect.DeepEqual(jobs, want) {
		t.Fatalf("Jobs = %+v, %v, want %+v", jobs, err, want)
	}
	durations, err := a.RecentBatchDurations(t.Context(), 1)
	if err != nil || !reflect.DeepEqual(durations, []int64{300}) {
		t.Fatalf("RecentBatchDurations = %v, %v", durations, err)
	}
}

func TestRedispatch(t *testing.T) {
	calls := 0
	a := serve(t, nil, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost || r.URL.Path != repo+"/actions/workflows/tick.yml/dispatches" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !reflect.DeepEqual(body, map[string]any{"ref": "release/v2"}) {
			t.Errorf("dispatch body = %v, %v", body, err)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	a.cfg.TickWorkflow = ".github/workflows/tick.yml"
	a.cfg.BaseBranch = "release/v2"
	if err := a.Redispatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("dispatch calls = %d, want 1", calls)
	}
}
