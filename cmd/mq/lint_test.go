package main

import (
	"bytes"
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
