package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/millstonehq/mergequeue/internal/ci/actions"
	"github.com/millstonehq/mergequeue/internal/config"
	"github.com/millstonehq/mergequeue/internal/machine"
	"github.com/millstonehq/mergequeue/internal/store"
)

const configText = `
repository = "example/project"
base_branch = "main"
label = "queue"
max_batch = 3
merge_method = "squash"
[admission]
ready_within = "10m"
required_checks = ["PR checks"]
[ci]
required = ["CI"]
replay = ".github/workflows/mq-replay.yml"
tick = ".github/workflows/mq-tick.yml"
start_limit = "5m"
batch_timeout = "40m"
replay_limit = "40m"
publish_limit = "5m"
[store]
url = "s3://bucket/prefix"
region = "us-east-1"
`

func inConfiguredDir(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.WriteFile("mergequeue.toml", []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
}

func TestHelpAndVersionNeedNoConfiguration(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{nil, {"help"}, {"version"}} {
		var out bytes.Buffer
		if err := run(t.Context(), args, &out, &out, func(string) string { return "" }); err != nil || out.Len() == 0 {
			t.Errorf("mq %v: %v, output %q", args, err, out.String())
		}
	}
}

func TestUnknownCommand(t *testing.T) {
	var out bytes.Buffer
	err := run(t.Context(), []string{"verdict"}, &out, &out, func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("mq verdict: %v", err)
	}
}

func TestTickRefusesWithoutBothTokens(t *testing.T) {
	inConfiguredDir(t)
	for _, env := range []map[string]string{
		{},
		{"MQ_FORGE_TOKEN": "f"},
		{"MQ_PUSH_TOKEN": "p"},
	} {
		var out bytes.Buffer
		err := run(t.Context(), []string{"tick"}, &out, &out, func(k string) string { return env[k] })
		if err == nil || !strings.Contains(err.Error(), "MQ_PUSH_TOKEN") {
			t.Errorf("tokens %v: %v", env, err)
		}
	}
}

func TestQueueIsWiredFromTheConfiguration(t *testing.T) {
	inConfiguredDir(t)
	env := map[string]string{"MQ_FORGE_TOKEN": "f", "MQ_PUSH_TOKEN": "p"}
	var out bytes.Buffer
	cfg, s := loadForTest(t)
	q, err := openQueue(cfg, s, func(k string) string { return env[k] }, &out, "")
	if err != nil {
		t.Fatal(err)
	}
	ci, ok := q.CI.(*actions.Actions)
	if q.Forge == nil || !ok || ci == nil || q.ReadSlots == nil || q.Config.MaxBatch != 3 ||
		q.Method != "squash" || q.Config.BatchTimeout.Minutes() != 40 || q.Version != version {
		t.Fatalf("queue wired as %+v", q)
	}
}

func TestReportNeedsCIIdentity(t *testing.T) {
	inConfiguredDir(t)
	t.Setenv("GITHUB_RUN_ID", "")
	t.Setenv("CI_PIPELINE_ID", "")
	var out bytes.Buffer
	err := run(t.Context(), []string{"report", "--job", "test", "--whole", "make test"}, &out, &out, os.Getenv)
	if err == nil || !strings.Contains(err.Error(), "GITHUB_RUN_ID") {
		t.Fatalf("mq report outside Actions: %v", err)
	}
}

func loadForTest(t *testing.T) (cfg config.Config, s store.Store) {
	t.Helper()
	cfg, err := config.Load("mergequeue.toml")
	if err != nil {
		t.Fatal(err)
	}
	s, err = openStore(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, s
}

func TestReportStartFromCLI(t *testing.T) {
	inConfiguredDir(t)
	t.Setenv("GITHUB_RUN_ID", "1")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPut || r.URL.Path != "/bucket/prefix/reports/1/1/unit/start.json" ||
			string(body) != `{"rerun":"./run-tests"}` {
			t.Errorf("unexpected report request: %s %s, body %q, error %v", r.Method, r.URL.Path, body, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	cfg := configText + "endpoint = \"" + server.URL + "\"\n"
	if err := os.WriteFile("mergequeue.toml", []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	args := []string{"report", "--start", "--job", "unit", "--rerun", "./run-tests"}
	if err := run(t.Context(), args, &out, &out, os.Getenv); err != nil {
		t.Fatal(err)
	}
}

func TestGitLabQueueFromConfig(t *testing.T) {
	inConfiguredDir(t)
	ctx := t.Context()
	head := strings.Repeat("f", 40)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const project = "/api/v4/projects/group%2Fsubgroup%2Fapp"
		if r.Header.Get("PRIVATE-TOKEN") != "test-only" {
			t.Error("missing forge credential")
		}
		switch r.Method + " " + r.URL.EscapedPath() {
		case "GET " + project + "/merge_requests":
			if q := r.URL.Query(); q.Get("labels") != "queue" || q.Get("target_branch") != "main" {
				t.Errorf("merge request query %v", q)
			}
			io.WriteString(w, "[]")
		case "GET " + project + "/pipelines":
			if r.URL.Query().Get("sha") != head {
				t.Errorf("pipeline query %v", r.URL.Query())
			}
			io.WriteString(w, `[{"id":42,"ref":"mq/batch-0123456789abcdef","sha":"`+head+`"}]`)
		case "GET " + project + "/pipelines/42/jobs":
			io.WriteString(w, `[{"id":7,"name":"CI","status":"success"}]`)
		case "POST " + project + "/pipeline":
			var req struct {
				Ref       string
				Variables []struct{ Key, Value string }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Ref != "main" ||
				len(req.Variables) != 1 || req.Variables[0].Key != "MQ_TICK" || req.Variables[0].Value != "tick-main" {
				t.Errorf("tick request %+v, %v", req, err)
			}
			io.WriteString(w, `{"id":43}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.EscapedPath())
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	text := "forge = \"gitlab\"\nbase_url = \"" + server.URL + "\"\n" + configText
	text = strings.NewReplacer("example/project", "group/subgroup/app", ".github/workflows/mq-replay.yml", "mq replay",
		".github/workflows/mq-tick.yml", "tick-main").Replace(text)
	if err := os.WriteFile("mergequeue.toml", []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, s := loadForTest(t)
	env := map[string]string{"MQ_FORGE_TOKEN": "test-only", "MQ_PUSH_TOKEN": "push-only"}
	q, err := openQueue(cfg, s, func(k string) string { return env[k] }, io.Discard, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if changes, err := q.Forge.Changes(ctx); err != nil || len(changes) != 0 {
		t.Fatalf("Changes = %v, %v", changes, err)
	}
	if runs, err := q.CI.Runs(ctx, head); err != nil || runs.State != machine.RunPassed {
		t.Fatalf("Runs = %+v, %v", runs, err)
	}
	if err := q.CI.Redispatch(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestGitLabTickProjectRunsTheNextTick(t *testing.T) {
	inConfiguredDir(t)
	var created []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Ref       string
			Variables []struct{ Key, Value string }
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Variables) != 1 ||
			req.Variables[0].Key != "MQ_TICK" || req.Variables[0].Value != "tick-app" {
			t.Errorf("unexpected %s %s %+v", r.Method, r.URL.EscapedPath(), req)
		}
		created = append(created, r.URL.EscapedPath()+" "+req.Ref)
		io.WriteString(w, `{"id":43}`)
	}))
	defer server.Close()
	text := "forge = \"gitlab\"\nbase_url = \"" + server.URL + "\"\n" + configText
	text = strings.NewReplacer("example/project", "group/app", ".github/workflows/mq-replay.yml", "mq replay",
		".github/workflows/mq-tick.yml", "tick-app\"\ntick_project = \"group/ticks\"\ntick_ref = \"queues").Replace(text)
	if err := os.WriteFile("mergequeue.toml", []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, s := loadForTest(t)
	env := map[string]string{"MQ_FORGE_TOKEN": "test-only", "MQ_PUSH_TOKEN": "push-only"}
	q, err := openQueue(cfg, s, func(k string) string { return env[k] }, io.Discard, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := q.CI.Redispatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/api/v4/projects/group%2Fticks/pipeline queues"}; !slices.Equal(created, want) {
		t.Fatalf("created %v, want %v", created, want)
	}
}
