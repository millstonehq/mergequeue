package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/millstonehq/mergequeue/internal/ci/actions"
	"github.com/millstonehq/mergequeue/internal/config"
	"github.com/millstonehq/mergequeue/internal/core"
	"github.com/millstonehq/mergequeue/internal/forge/github"
	"github.com/millstonehq/mergequeue/internal/store"
	"github.com/millstonehq/mergequeue/internal/store/dir"
	"github.com/millstonehq/mergequeue/internal/store/s3"
	"github.com/millstonehq/mergequeue/internal/tick"
)

func writeConfig(t *testing.T, forge, storeURL, options string) {
	t.Helper()
	settings := fmt.Sprintf(`
forge = %q
repository = "example/project"
base_branch = "main"
label = "queue"
max_batch = 3
base_drift_paths = ["pins/**/*.yml"]
[ci]
replay = "replay.yml"
tick = ".github/workflows/tick.yml"
job_timeout = "10m"
start_limit = "2m"
[store]
url = %q
%s
`, forge, storeURL, options)
	if err := os.WriteFile("mergequeue.toml", []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestProviderConstruction(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	for _, tc := range []struct {
		url, options string
		want         store.Store
	}{
		{"file://" + t.TempDir(), "", (*dir.Store)(nil)},
		{"s3://queue/records", "region = \"test-region\"\nendpoint = \"http://localhost:9000\"\npath_style = false", (*s3.Store)(nil)},
	} {
		t.Run(fmt.Sprintf("%T", tc.want), func(t *testing.T) {
			writeConfig(t, "github", tc.url, tc.options)
			cfg, err := config.Load("mergequeue.toml")
			if err != nil {
				t.Fatal(err)
			}
			s, closeStore, err := openStore(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer closeStore()
			q, err := openQueue(cfg, s, github.Config{Token: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			if reflect.TypeOf(q.Store) != reflect.TypeOf(tc.want) {
				t.Fatalf("store = %T, want %T", q.Store, tc.want)
			}
			if _, ok := q.Forge.(*github.Forge); !ok {
				t.Fatalf("forge = %T", q.Forge)
			}
			if _, ok := q.CI.(*actions.Actions); !ok {
				t.Fatalf("CI = %T", q.CI)
			}
		})
	}
	t.Setenv("MQ_FORGE_TOKEN", "")
	for _, tc := range []struct{ forge, errorText string }{
		{"github", "MQ_FORGE_TOKEN is required"},
		{"gitlab", `forge "gitlab" is not implemented`},
	} {
		writeConfig(t, tc.forge, "file://"+t.TempDir(), "")
		if err := run(t.Context(), []string{"tick"}, &bytes.Buffer{}, nil); err == nil || !strings.Contains(err.Error(), tc.errorText) {
			t.Fatalf("%s tick = %v, want %q", tc.forge, err, tc.errorText)
		}
	}
}

func TestQueueCommandsWithGitHubAndDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	dirPath := t.TempDir()
	writeConfig(t, "github", "file://"+dirPath, "")
	key := core.BatchKey("base", []core.Member{{ID: 8, Head: "head"}})
	var withBatch, tickError atomic.Bool
	var dispatches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/repos/example/project")
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Errorf("missing fixture token on %s", path)
		}
		switch path {
		case "/git/ref/heads/main":
			if tickError.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"object":{"sha":"base"}}`)
		case "/pulls":
			fmt.Fprint(w, `[]`)
		case "/git/matching-refs/heads/mq/batch-":
			if withBatch.Load() {
				fmt.Fprintf(w, `[{"ref":"refs/heads/mq/batch-%s","object":{"sha":"tip"}}]`, key[:16])
			} else {
				fmt.Fprint(w, `[]`)
			}
		case "/git/commits/tip":
			fmt.Fprint(w, `{"message":"Batch\n\nMq-Base: base\nMq-Candidate: fixture\nMq-Change: 8 head","parents":[{"sha":"base"}]}`)
		case "/git/refs/heads/mq/batch-" + key[:16]:
			if r.Method != http.MethodDelete {
				t.Errorf("unexpected batch request method %s", r.Method)
			}
			withBatch.Store(false)
			w.WriteHeader(http.StatusNoContent)
		case "/actions/workflows/tick.yml/dispatches":
			var dispatch struct{ Ref string }
			if err := json.NewDecoder(r.Body).Decode(&dispatch); err != nil || r.Method != http.MethodPost || dispatch.Ref != "main" {
				t.Errorf("unexpected tick dispatch: %s %+v, %v", r.Method, dispatch, err)
			}
			dispatches.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/actions/workflows/replay.yml/runs":
			fmt.Fprint(w, `{"workflow_runs":[]}`)
		case "/actions/runs":
			if r.URL.Query().Get("status") == "completed" {
				fmt.Fprint(w, `{"workflow_runs":[]}`)
				return
			}
			if r.URL.Query().Get("head_sha") != "tip" {
				t.Errorf("unexpected Actions run query: %s", r.URL)
			}
			fmt.Fprintf(w, `{"workflow_runs":[{"id":43,"head_branch":"mq/slot-%s-1","status":"in_progress"},{"id":42,"head_branch":"mq/batch-%s","name":"CI","status":"completed","conclusion":"failure","run_attempt":1}]}`, key[:16], key[:16])
		case "/actions/runs/42":
			fmt.Fprint(w, `{"id":42,"name":"CI","path":".github/workflows/ci.yml","run_attempt":1}`)
		case "/actions/runs/42/jobs":
			fmt.Fprint(w, `{"jobs":[{"id":5,"name":"unit","status":"completed","conclusion":"failure"}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	connect := func(cfg config.Config, s store.Store) (tick.Queue, error) {
		return openQueue(cfg, s, github.Config{BaseURL: server.URL, Token: "fixture", HTTPClient: server.Client()})
	}
	var output bytes.Buffer
	if err := run(t.Context(), []string{"tick"}, &output, connect); err != nil {
		t.Fatal(err)
	}
	var entry struct{ Action core.ActionKind }
	if err := json.Unmarshal(output.Bytes(), &entry); err != nil || entry.Action != core.ActWait {
		t.Fatalf("tick = %s, %v", &output, err)
	}
	output.Reset()
	if err := run(t.Context(), []string{"tick", "--loop"}, &output, connect); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(output.Bytes(), &entry); err != nil || entry.Action != core.ActWait {
		t.Fatalf("idle loop = %s, %v", &output, err)
	}
	tickError.Store(true)
	if err := run(t.Context(), []string{"tick", "--loop", "--job-timeout=2m"}, &output, connect); err == nil {
		t.Fatal("loop succeeded after a forge error")
	}
	tickError.Store(false)
	output.Reset()
	if err := run(t.Context(), []string{"status", "--json"}, &output, connect); err != nil {
		t.Fatal(err)
	}
	var status tick.Status
	if err := json.Unmarshal(output.Bytes(), &status); err != nil || status.QueueDepth != 0 || status.LastDecisionTime != nil {
		t.Fatalf("status = %s, %v", &output, err)
	}
	withBatch.Store(true)
	ctx := t.Context()
	s, err := dir.Open(dirPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := run(ctx, []string{"plan"}, &output, connect); err != nil {
		t.Fatal(err)
	}
	plan, err := getJSON[replayPlan](ctx, s, "runs/"+key+"/plan.json")
	if err != nil || plan == nil || !plan.WholeJob || plan.JobName != "unit" || plan.WorkflowRef != ".github/workflows/ci.yml" || len(plan.Commits) != 2 || plan.Commits[1] != "tip" {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
	output.Reset()
	if err := run(ctx, []string{"tick", "--loop", "--job-timeout=2m"}, &output, connect); err != nil {
		t.Fatal(err)
	}
	if dispatches.Load() != 1 || withBatch.Load() {
		t.Fatalf("due loop = %s, dispatch count = %d, batch still open = %v", &output, dispatches.Load(), withBatch.Load())
	}
}
