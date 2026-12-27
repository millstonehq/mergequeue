package lint

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const requiredWorkflow = `name: Suite
on:
  push:
    branches: [main, 'mq/batch-*']
jobs:
  unit:
    if: needs.changes.outputs.unit == 'true'
    runs-on: ubuntu-latest
    steps:
      - uses: ./.github/actions/tests
`

const replayWorkflow = `run-name: mq replay ${{inputs.head}}
on:
  workflow_dispatch:
    inputs:
      key: {type: string}
      head: {type: string}
      commits: {type: string}
      jobs: {type: string}
jobs:
  replay:
    runs-on: ubuntu-latest
    timeout-minutes: 1
    steps:
      - run: ./replay
`

func TestActionsRules(t *testing.T) {
	for _, tc := range []struct {
		name, rule, old, replacement string
		replay                       bool
	}{
		{"batch branch missing", batchTrigger, ", 'mq/batch-*'", "", false},
		{"batch path filter", batchTrigger, "branches: [main, 'mq/batch-*']", "branches: ['mq/batch-*']\n    paths-ignore: ['docs/**']", false},
		{"batch branch partly excluded", batchTrigger, "'mq/batch-*'", "'mq/batch-*', '!mq/batch-a*'", false},
		{"state push allowed", noStateCI, "main, 'mq/batch-*'", "main, 'mq/batch-*', 'mq/st*'", false},
		{"temporary pushes allowed", noStateCI, "main, 'mq/batch-*'", "'mq/**', '!mq/state'", false},
		{"dispatch missing", replayFits, "workflow_dispatch:", "workflow_call:", true},
		{"key missing", replayFits, "key:", "other:", true},
		{"head missing", replayFits, "head:", "other:", true},
		{"commits missing", replayFits, "commits:", "other:", true},
		{"jobs missing", replayFits, "jobs:", "other:", true},
		{"title missing", replayFits, "run-name:", "#", true},
		{"wrong title", replayFits, "mq replay", "replay", true},
		{"literal title", replayFits, "${{inputs.head}}", "inputs.head", true},
		{"wrong input", replayFits, "inputs.head", "inputs.headline", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, failing := range []bool{false, true} {
				required, replay := requiredWorkflow, replayWorkflow
				if failing {
					if tc.replay {
						replay = strings.Replace(replay, tc.old, tc.replacement, 1)
					} else {
						required = strings.Replace(required, tc.old, tc.replacement, 1)
					}
				}
				suite := parseFixture(t, "suite.yml", required)
				slot := parseFixture(t, "replay.yml", replay)
				findings := check([]workflow{suite, slot}, []string{"Suite"}, ".github/workflows/replay.yml", nil)
				found := slices.ContainsFunc(findings, func(f Finding) bool { return f.Rule == tc.rule })
				if found != failing || (!failing && len(findings) != 0) {
					t.Fatalf("failing fixture=%t, findings=%+v, rule=%s", failing, findings, tc.rule)
				}
			}
		})
	}
}

func parseFixture(t *testing.T, file, source string) workflow {
	t.Helper()
	w, err := parseWorkflow(file, []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestReplayFile(t *testing.T) {
	valid := parseFixture(t, "other.yml", replayWorkflow)
	wrong := parseFixture(t, "replay.yml", requiredWorkflow)
	for _, files := range [][]workflow{{valid}, {valid, wrong}} {
		got := check(files, nil, "replay.yml", nil)
		if len(got) == 0 || got[0].Rule != replayFits {
			t.Fatalf("accepted unrelated replay workflow: %+v", got)
		}
	}
}

func TestNoShellParser(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("list lint sources: %v", err)
	}
	for _, file := range files {
		src, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range src.Imports {
			name, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if name == "mvdan.cc/sh" || strings.HasPrefix(name, "mvdan.cc/sh/") {
				t.Errorf("%s imports %s: lint must not parse shell", file, name)
			}
		}
	}
}

func TestActionsPushFilters(t *testing.T) {
	for _, tc := range []struct {
		event                   string
		batch, state, temporary bool
	}{
		{`push`, true, true, true},
		{`[push, pull_request]`, true, true, true},
		{`{push: null, workflow_dispatch: null}`, true, true, true},
		{`{push:, workflow_dispatch: null}`, true, true, true},
		{`{schedule: [{cron: '0 0 * * *'}], workflow_run: {workflows: [Suite], types: [completed]}}`, false, false, false},
		{`{pull_request: {types: [opened]}, push: {branches: ['mq/batch-*']}}`, true, false, false},
		{`pull_request`, false, false, false},
		{`{push: {tags: ['**']}}`, false, false, false},
		{`{push: {branches-ignore: [mq/state, 'mq/tmp-*']}}`, true, false, false},
		{`{push: {branches: ['mq/**', '!mq/**', 'mq/batch-*']}}`, true, false, false},
		{`{push: {branches: ['mq/batch-[0-9a-f]+', 'mq/tmp-example']}}`, false, false, true},
		{`{push: {branches: ['mq/batch-*', '!mq/batch-f*', 'mq/batch-f*']}}`, true, false, false},
		{`{push: {branches: ['mq/*', '!mq/state', '!mq/tmp-*'], paths: ['src/**']}}`, false, false, false},
	} {
		t.Run(tc.event, func(t *testing.T) {
			w := parseFixture(t, "suite.yaml", "on: "+tc.event)
			if w.batchPush != tc.batch || w.statePush != tc.state || w.temporaryPush != tc.temporary {
				t.Fatalf("got batch=%t state=%t temporary=%t", w.batchPush, w.statePush, w.temporaryPush)
			}
		})
	}
}
