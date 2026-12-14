package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/millstonehq/mergequeue/internal/config"
	"github.com/millstonehq/mergequeue/internal/store"
)

const configText = `
repository = "example/project"
base_branch = "main"
label = "queue"
max_batch = 3
merge_method = "squash"
[admission]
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
	q, ci, err := openQueue(cfg, s, func(k string) string { return env[k] }, &out)
	if err != nil {
		t.Fatal(err)
	}
	if q.Forge == nil || q.CI == nil || ci == nil || q.ReadSlots == nil || q.Config.MaxBatch != 3 ||
		q.Method != "squash" || q.Config.BatchTimeout.Minutes() != 40 || q.Version != version {
		t.Fatalf("queue wired as %+v", q)
	}
}

func TestReportRunsOnlyInActions(t *testing.T) {
	inConfiguredDir(t)
	t.Setenv("GITHUB_RUN_ID", "")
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
