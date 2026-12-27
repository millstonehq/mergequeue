package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestLintCommandLevels(t *testing.T) {
	for _, tc := range []struct {
		level string
		want  string
		fail  bool
	}{
		{"off", "lint passed (no enforce findings)", false},
		{"observe", "observe replay-fits", false},
		{"enforce", "enforce replay-fits", true},
	} {
		t.Run(tc.level, func(t *testing.T) {
			t.Chdir(t.TempDir())
			cfg := configText + fmt.Sprintf(`
[lint]
replay-fits = %q
report-start = "enforce"
report-always = "enforce"
junit = "enforce"
rerun-reads-ids = "enforce"
`, tc.level)
			if err := os.WriteFile("mergequeue.toml", []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(".github/workflows", 0o755); err != nil {
				t.Fatal(err)
			}
			const workflow = `name: CI
on: {push: {branches: ['mq/batch-*']}}
jobs:
  tests:
    runs-on: ubuntu-latest
    steps:
      - run: ./tests
`
			if err := os.WriteFile(".github/workflows/suite.yml", []byte(workflow), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err := run(t.Context(), []string{"lint"}, &out, &out, func(string) string {
				t.Fatal("lint must not look up credentials")
				return ""
			})
			if (err != nil) != tc.fail || !strings.Contains(out.String(), tc.want) ||
				(tc.level == "off" && strings.Contains(out.String(), "replay-fits")) {
				t.Fatalf("mq lint: error %v, output %q", err, out.String())
			}
		})
	}
}

func TestGitLabLintCommand(t *testing.T) {
	const merged = `workflow:
  name: "${MQ_REPLAY_NAME}"
  rules:
    - if: '$CI_PIPELINE_SOURCE == "api"'
unit:
  rules:
    - if: '$CI_COMMIT_BRANCH'
`
	for _, tc := range []struct {
		name, yaml, want                 string
		allowFailure, missingShard, fail bool
	}{
		{name: "resolved jobs and rules", yaml: merged},
		{name: "required shard missing", yaml: merged,
			missingShard: true, fail: true, want: `enforce batch-trigger mergequeue.toml: required job "unit"`},
		{name: "allow failure", yaml: merged,
			allowFailure: true, fail: true, want: "enforce batch-trigger .gitlab-ci.yml:unit 2/2"},
		{name: "allow failure for specific exit codes",
			yaml: merged + "  allow_failure:\n    exit_codes: [1]\n",
			fail: true, want: "enforce batch-trigger .gitlab-ci.yml:unit 2/2"},
		{name: "wrong workflow name",
			yaml: strings.ReplaceAll(merged, "${MQ_REPLAY_NAME}", "Pipeline"),
			fail: true, want: "enforce replay-fits .gitlab-ci.yml: workflow:name must use $MQ_REPLAY_NAME"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if r.Method != http.MethodGet || r.URL.EscapedPath() != "/api/v4/projects/example%2Fproject/ci/lint" ||
					query.Get("content_ref") != "release/stable" || query.Get("include_jobs") != "true" ||
					len(query) != 2 || r.Header.Get("PRIVATE-TOKEN") != "test" {
					t.Error("unexpected GitLab CI Lint request")
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				jobs := []map[string]any{{
					"name": "unit 1/2", "script": []string{"./tests"}, "allow_failure": false,
				}}
				if !tc.missingShard {
					jobs = append(jobs, map[string]any{
						"name": "unit 2/2", "script": []string{"./tests"}, "allow_failure": tc.allowFailure,
					})
				}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(map[string]any{
					"valid": true, "errors": []string{}, "warnings": []string{}, "includes": []any{},
					"merged_yaml": tc.yaml, "jobs": jobs,
				}); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()

			t.Chdir(t.TempDir())
			cfg := fmt.Sprintf("forge = \"gitlab\"\nbase_url = %q\n", server.URL) +
				strings.NewReplacer(`base_branch = "main"`, `base_branch = "release/stable"`, `required = ["CI"]`, `required = ["unit"]`).Replace(configText)
			if err := os.WriteFile("mergequeue.toml", []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err := run(t.Context(), []string{"lint"}, &out, &out, func(name string) string {
				if name != "MQ_FORGE_TOKEN" {
					t.Fatalf("unexpected environment lookup %q", name)
				}
				return "test"
			})
			if tc.want == "" {
				tc.want = "lint passed (no enforce findings)\n"
				if out.String() != tc.want {
					t.Fatalf("mq lint: error %v, output %q, want %q", err, out.String(), tc.want)
				}
			}
			if (err != nil) != tc.fail || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("mq lint: error %v, output %q, want %q", err, out.String(), tc.want)
			}
		})
	}
}

func TestReadmeWorkflows(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(".github/workflows", 0755); err != nil {
		t.Fatal(err)
	}
	example := func(path, marker, format string) {
		t.Helper()
		_, section, found := strings.Cut(string(readme), marker)
		_, rest, opened := strings.Cut(section, "```"+format+"\n")
		source, _, closed := strings.Cut(rest, "```")
		if !found || !opened || !closed {
			t.Fatalf("missing README example for %s", path)
		}
		if err := os.WriteFile(path, []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	example("mergequeue.toml", "## Set up on GitHub", "toml")
	for _, path := range []string{".github/workflows/ci.yml", ".github/workflows/mq-replay.yml"} {
		example(path, "Save this example as `"+path+"`", "yaml")
	}
	var out bytes.Buffer
	if err := run(t.Context(), []string{"lint"}, &out, &out, os.Getenv); err != nil || out.String() != "lint passed (no enforce findings)\n" {
		t.Fatalf("mq lint on README examples: %v, output %q", err, out.String())
	}
}
