package lint

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLocalCompositeReports(t *testing.T) {
	const wrapper = `inputs:
  junit:
    default: reports/*.xml
  rerun:
    default: './tests "$MQ_TEST_IDS_FILE"'
runs:
  using: composite
  steps:
    - uses: ./actions/report
      with:
        junit: ${{ inputs.junit }}
        rerun: ${{ inputs.rerun }}
`
	const arrayReport = `inputs:
  job:
    default: unit
  junit:
    default: reports/*.xml
  rerun:
    default: './tests "$MQ_TEST_IDS_FILE"'
runs:
  using: composite
  steps:
    - shell: bash
      run: |
        args=(--job "${{ inputs.job }}")
        [ -n "${{ inputs.junit }}" ] && args+=(--junit "${{ inputs.junit }}")
        [ -n "${{ inputs.rerun }}" ] && args+=(--rerun "${{ inputs.rerun }}")
        mq report "${args[@]}"
`
	const literalReport = `runs:
  using: composite
  steps:
    - shell: bash
      run: mq report --junit '${{ inputs.junit }}' --rerun '${{ inputs.rerun }}'
inputs:
  junit:
    default: reports/default.xml
  rerun:
    default: './tests "$OTHER_FILE"'
`
	const local = "./actions/wrapper"
	for _, tc := range []struct {
		name, uses, condition, wrapper, report string
		want                                   []string
	}{
		{"array arguments through two actions", local, "${{ !cancelled() }}", wrapper, arrayReport, nil},
		{"branch-filtered report", local, "${{ !cancelled() && (github.ref == 'refs/heads/main' || startsWith(github.ref, 'refs/heads/mq/batch-')) }}", wrapper, arrayReport, nil},
		{"conditional non-cancellation", local, "${{ !cancelled() && inputs.x }}", wrapper, arrayReport, nil},
		{"failure or input", local, "failure() || x", wrapper, arrayReport, nil},
		{"branch filter alone", local, "github.ref == 'refs/heads/main'", wrapper, arrayReport, []string{reportAlways}},
		{"explicit success only", local, "success() && x", wrapper, arrayReport, []string{reportAlways}},
		{"empty condition", local, "", wrapper, arrayReport, []string{reportAlways}},
		{"quoted status text", local, "inputs.x == 'it''s failure()'", wrapper, arrayReport, []string{reportAlways}},
		{"status name as property", local, "inputs.always", wrapper, arrayReport, []string{reportAlways}},
		{"uppercase status name", local, "${{ (ALWAYS ( )) && inputs.x }}", wrapper, arrayReport, nil},
		{"calling step always and inputs forwarded", local, "always()", wrapper, literalReport, []string{reportStart}},
		{"input defaults at report action", "./actions/report", "always()", "", literalReport, []string{reportStart, rerunIDs}},
		{"calling step input overrides default", local + "\n        with:\n          rerun: './tests'", "always()", wrapper, literalReport, []string{reportStart, rerunIDs}},
		{"remote action", "example/report@v1", "always()", "", "", []string{reportAlways, reportStart, junit, rerunIDs}},
		{"docker action", "./actions/report", "always()", "", "runs: {using: docker, image: Dockerfile}", []string{reportAlways, reportStart, junit, rerunIDs}},
		{"cycle", local, "always()", wrapper, "runs: {using: composite, steps: [{uses: ./actions/../actions/wrapper}]}", []string{reportAlways, reportStart, junit, rerunIDs}},
		{"nested condition restricts caller", local, "always()", wrapper, strings.Replace(literalReport, "- shell:", "- if: success()\n      shell:", 1), []string{reportAlways, reportStart}},
		{"caller condition restricts nested step", local, "success()", wrapper, strings.Replace(literalReport, "- shell:", "- if: always()\n      shell:", 1), []string{reportAlways, reportStart}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeActionsFixture(t, root, ".github/workflows/replay.yml", replayWorkflow)
			workflow := requiredWorkflow[:strings.Index(requiredWorkflow, "    steps:")] + "    steps:\n      - if: " + tc.condition + "\n        uses: " + tc.uses + "\n"
			writeActionsFixture(t, root, ".github/workflows/suite.yml", workflow)
			if tc.wrapper != "" {
				writeActionsFixture(t, root, "actions/wrapper/action.yml", tc.wrapper)
			}
			if tc.report != "" {
				writeActionsFixture(t, root, "actions/report/action.yaml", tc.report)
			}
			findings, err := CheckGitHubActions(root, []string{"Suite"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, finding := range findings {
				got = append(got, finding.Rule)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("findings = %+v, want %v", findings, tc.want)
			}
		})
	}
}

func TestUnknownReportFlagsAndTimeouts(t *testing.T) {
	for _, arguments := range []string{
		`"${args[@]}"`,
		`$options`,
		`"$(printf '%s' "$options")"`,
		`$(printf '%s' "$(nested)"; echo "$options")`,
		`"${{ inputs.options }}"`,
	} {
		t.Run(arguments, func(t *testing.T) {
			required := requiredWorkflow[:strings.Index(requiredWorkflow, "    steps:")] + "    steps:\n      - if: always()\n        run: |\n          mq report " + arguments + "\n"
			required = strings.Replace(required, "timeout-minutes: 10", "timeout-minutes: ${{ matrix.timeout }}", 1)
			replay := strings.ReplaceAll(replayWorkflow, "timeout-minutes: 10", "timeout-minutes: 5")
			assertNoFindings(t, required, replay)
			replay = strings.ReplaceAll(replayWorkflow, "timeout-minutes: 10", "timeout-minutes: ${{ inputs.budget }}")
			assertNoFindings(t, requiredWorkflow, replay)
		})
	}
}

func assertNoFindings(t *testing.T, required, replay string) {
	t.Helper()
	suite := parseFixture(t, "suite.yml", required)
	slot := parseFixture(t, "replay.yml", replay)
	if findings := check([]workflow{suite, slot}, []string{"Suite"}, nil); len(findings) != 0 {
		t.Fatalf("findings = %+v", findings)
	}
}

func writeActionsFixture(t *testing.T, root, path, data string) {
	t.Helper()
	file := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}
