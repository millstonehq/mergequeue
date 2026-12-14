package lint

import (
	"slices"
	"strings"
	"testing"
)

const requiredWorkflow = `name: Suite
on:
  push:
    branches: [main, 'mq/batch-*']
jobs:
  unit:
    timeout-minutes: 10
    steps:
      - run: ./bin/mq report --start --rerun './tests --ids "$MQ_TEST_IDS_FILE"'
      - run: ./tests
      - if: ${{ always() }}
        run: |
          # Report even when the suite fails.
          ./bin/mq report --job unit \
            --whole ./tests --junit 'reports/*.xml'
`

const replayWorkflow = `on: workflow_dispatch
jobs:
  plan:
    timeout-minutes: 2
    steps:
      - run: bin/mq plan
  replay:
    timeout-minutes: 10
    steps:
      - run: '"$RUNNER_TEMP/mq" slot "$MQ_SLOT"'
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
		{"report skipped after failure", reportAlways, "${{ always() }}", "success()", false},
		{"start alone is not a completion report", reportAlways, "report --job unit", "report --start --job unit", false},
		{"report only mentioned in a string", reportAlways, "./bin/mq report --job unit", "echo ./bin/mq report --job unit", false},
		{"start missing", reportStart, "report --start", "report --start=false", false},
		{"start occurs after setup", reportStart, "steps:\n", "steps:\n      - uses: example/setup@v1\n", false},
		{"junit missing", junit, " --junit 'reports/*.xml'", "", false},
		{"rerun ignores ids", rerunIDs, "$MQ_TEST_IDS_FILE", "$OTHER_FILE", false},
		{"required timeout missing", replayFits, "timeout-minutes: 10", "# timeout omitted", false},
		{"replay timeout too short", replayFits, "timeout-minutes: 10", "timeout-minutes: 9", true},
		{"no slot command", replayFits, " slot ", " plan ", true},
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
				findings := check([]workflow{suite, slot}, []string{"Suite"}, nil)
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
	reader := actionsReader{}
	w, err := reader.parseWorkflow(file, []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestRequiredJobsExcludedFromPush(t *testing.T) {
	for _, tc := range []struct {
		condition string
		excluded  bool
	}{
		{`${{ github.event_name == 'pull_request' && github.event.action != 'closed' && (x || y) }}`, true},
		{`"push" != github.event_name && x`, true},
		{`'pull_request' == github.event_name`, true},
		{`github.event_name != 'pull_request' && x`, false},
		{`github.event_name == 'push'`, false},
		{`x || github.event_name == 'pull_request'`, false},
		{`github.event_name == 'pull_request' && x || y`, false},
		{`x && (github.event_name == 'pull_request' || y)`, false},
		{`contains('x && github.event_name != ''push'' && y', x)`, false},
		{`'x && github.event_name != "push" && y' == x`, false},
		{"", false},
	} {
		t.Run(tc.condition, func(t *testing.T) {
			source := requiredWorkflow + "  conditional:\n    if: >-\n      " + tc.condition + "\n    timeout-minutes: 99\n    steps:\n      - run: ./tests\n"
			suite := parseFixture(t, "suite.yml", source)
			slot := parseFixture(t, "replay.yml", replayWorkflow)
			findings := check([]workflow{suite, slot}, []string{"Suite"}, nil)
			if tc.excluded {
				if len(findings) != 0 {
					t.Fatalf("excluded job produced findings: %+v", findings)
				}
				return
			}
			for _, rule := range []string{reportAlways, reportStart, junit, rerunIDs, replayFits} {
				if !slices.ContainsFunc(findings, func(f Finding) bool { return f.Rule == rule }) {
					t.Errorf("missing %s finding: %+v", rule, findings)
				}
			}
		})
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
