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
		{"observe", "observe report-start", false},
		{"enforce", "enforce report-start", true},
	} {
		t.Run(tc.level, func(t *testing.T) {
			t.Chdir(t.TempDir())
			cfg := configText + "\n[lint]\nreport-start = \"" + tc.level + "\"\n"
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
    timeout-minutes: 10
    steps:
      - if: always()
        run: mq report --junit report.xml --rerun './tests "$MQ_TEST_IDS_FILE"'
  replay:
    timeout-minutes: 10
    steps:
      - run: mq slot 1
      - if: always()
        run: mq report --junit report.xml --rerun './tests "$MQ_TEST_IDS_FILE"'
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
				(tc.level == "off" && strings.Contains(out.String(), "report-start")) {
				t.Fatalf("mq lint: error %v, output %q", err, out.String())
			}
		})
	}
}

func TestGitLabLintCommand(t *testing.T) {
	const (
		start  = `mq report --start --job "$CI_JOB_NAME" --rerun './tests'`
		report = `mq report --job="$CI_JOB_NAME" --whole './tests' --junit report.xml --rerun './tests "$MQ_TEST_IDS_FILE"'`
		slot   = `mq slot "$CI_NODE_INDEX"`
		merged = `workflow:
  name: "${MQ_REPLAY_NAME}"
  rules:
    - if: '$CI_PIPELINE_SOURCE == "api"'
unit:
  rules:
    - if: '$CI_COMMIT_BRANCH'
`
	)
	for _, tc := range []struct {
		name, before, after, replay, yaml, want string
		allowFailure, missingShard, fail        bool
		level                                   string
	}{
		{name: "resolved jobs and rules", before: start, after: report, replay: slot, yaml: merged},
		{name: "required shard missing", before: start, after: report, replay: slot, yaml: merged,
			missingShard: true, fail: true, want: `enforce batch-trigger mergequeue.toml: required job "unit"`},
		{name: "allow failure", before: start, after: report, replay: slot, yaml: merged,
			allowFailure: true, fail: true, want: "enforce batch-trigger .gitlab-ci.yml:unit 2/2"},
		{name: "allow failure for specific exit codes", before: start, after: report, replay: slot,
			yaml: merged + "  allow_failure:\n    exit_codes: [1]\n",
			fail: true, want: "enforce batch-trigger .gitlab-ci.yml:unit 2/2"},
		{name: "report must survive failure", before: start, after: "echo 'mq report'", replay: slot, yaml: merged,
			fail: true, want: "enforce report-always .gitlab-ci.yml:unit 2/2"},
		{name: "bad final report", before: start, after: "mq report --junit report.xml", replay: slot, yaml: merged,
			fail: true, want: "enforce report-always .gitlab-ci.yml:unit 2/2"},
		{name: "missing start report", after: report, replay: slot, yaml: merged,
			want: "observe report-start .gitlab-ci.yml:unit 2/2"},
		{name: "missing start report enforced", after: report, replay: slot, yaml: merged, level: "enforce",
			fail: true, want: "enforce report-start .gitlab-ci.yml:unit 2/2"},
		{name: "missing start report off", after: report, replay: slot, yaml: merged, level: "off"},
		{name: "missing junit", before: start, after: `mq report --job "$CI_JOB_NAME" --whole './tests'`, replay: slot, yaml: merged,
			want: "observe junit .gitlab-ci.yml:unit 2/2"},
		{name: "rerun ignores failed test IDs", before: start,
			after: strings.ReplaceAll(report, ` "$MQ_TEST_IDS_FILE"`, ""), replay: slot, yaml: merged,
			want: "observe rerun-reads-ids .gitlab-ci.yml:unit 2/2"},
		{name: "missing replay slot", before: start, after: report, yaml: merged,
			fail: true, want: "enforce replay-fits CI workflows: no replay job runs mq slot"},
		{name: "wrong workflow name", before: start, after: report, replay: slot,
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
					"name": "unit 1/2", "before_script": []string{start}, "script": []string{"./tests"},
					"after_script": []string{report}, "allow_failure": false,
				}, {
					"name": "replay", "script": []string{tc.replay},
				}}
				if !tc.missingShard {
					jobs = append(jobs, map[string]any{
						"name": "unit 2/2", "before_script": []string{tc.before}, "script": []string{"./tests", report},
						"after_script": []string{tc.after}, "allow_failure": tc.allowFailure,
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
			if tc.level != "" {
				cfg += fmt.Sprintf("\n[lint]\nreport-start = %q\n", tc.level)
			}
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
