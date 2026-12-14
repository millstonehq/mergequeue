package lint

import (
	"slices"
	"strings"
	"testing"
)

func TestBatchCondition(t *testing.T) {
	const publish = `needs.changes.outputs.images == 'true' && (
		(github.ref == 'refs/heads/main' && github.event_name == 'push') ||
		github.event_name == 'workflow_dispatch' ||
		(github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository))`
	for _, tc := range []struct {
		expr     string
		skippedA bool
		want     truth
	}{
		{publish, false, isFalse},
		{`github.ref == 'refs/heads/main' && x`, false, isFalse},
		{`github.event_name != 'pull_request' && x`, false, unknown},
		{`x || github.ref == 'refs/heads/main'`, false, unknown},
		{`startsWith(github.ref, 'refs/heads/mq/batch-')`, false, isTrue},
		{`needs.a.result == 'success'`, true, isFalse},
		{`needs.a.result == 'success'`, false, unknown},
		{`!cancelled() && github.ref == 'refs/heads/main'`, false, isFalse},
		{`github.ref == 'refs/heads/main' && (`, false, unknown},
		{`!contains(needs.*.result, 'failure') && needs.a.result == 'success'`, true, isFalse},
		{`!contains(needs.*.result, 'failure')`, false, unknown},

		{"", false, isTrue},
		{`${{ !always() }}`, false, isFalse},
		{`success() || failure() || cancelled()`, false, unknown},
		{`x == 'lit'`, false, unknown},
		{`needs.a.outputs.result == 'success'`, true, unknown},
		{`always() && needs.A.result == 'SKIPPED'`, true, isTrue},
		{`'PUSH' == GitHub.event_name`, false, isTrue},
		{`'main' != github.ref_name`, false, isTrue},
		{`github.ref_name == 'mq/batch-abc'`, false, unknown},
		{`github.ref != 'refs/heads/mq/batch-abc'`, false, unknown},
		{`!startsWith(github.ref_name, 'MQ/')`, false, isFalse},
		{`startsWith(github.ref, 'refs/tags/')`, false, isFalse},
		{`startsWith(github.ref_name, 'mq/batch-a')`, false, unknown},
		{`contains(github.ref, 'HEADS/mq')`, false, isTrue},
		{`contains(github.ref, 'test')`, false, unknown},
		{`endsWith(github.ref, 'batch-')`, false, unknown},
		{`endsWith(github.event_name, 'SH')`, false, isTrue},
		{`contains('it''s (a || b)', 'IT''S')`, false, isTrue},
		{`contains(github.event_name, 'pull')`, false, isFalse},
		{`endsWith('test', x)`, false, unknown},
		{`contains(fromJSON(inputs.list), github.event_name)`, false, unknown},
		{`false && inputs.active || true && !false`, false, isTrue},
		{`!(x && false) && (true || x)`, false, isTrue},
		{`x || true && false`, false, unknown},
		{`(x || true) == 'test'`, false, unknown},
		{`(true && 'push' || 'other') == github.event_name`, false, isTrue},
		{`false == !true`, false, isTrue},
		{`'false' && !''`, false, isTrue},
		{`false == '' && true == '1'`, false, isTrue},
		{`false != 'null' && true != '0_1'`, false, isTrue},
		{`false &&`, false, unknown},
		{`false && != x`, false, unknown},
		{`false && 'oops`, false, unknown},
		{`false && contains('abc',)`, false, unknown},
		{`false && always(x)`, false, unknown},
		{`false unexpected`, false, unknown},
		{`false || )`, false, unknown},
		{`${{ false }`, false, unknown},
		{`${{ github.event_name == "pull_request" }}`, false, unknown},
	} {
		t.Run(tc.expr, func(t *testing.T) {
			if got := batchCondition(tc.expr, map[string]bool{"a": tc.skippedA}); got != tc.want {
				t.Fatalf("skipped a=%t: got %v, want %v", tc.skippedA, got, tc.want)
			}
		})
	}
}

func TestBatchNeeds(t *testing.T) {
	const chain = `  end:
    needs: [unit, middle]
    if: ${{ always() && needs.middle.result != 'skipped' }}
    timeout-minutes: 99
  middle:
    needs: build-inputs
    if: needs.build-inputs.result == 'success'
    timeout-minutes: 99
  build-inputs:
    if: github.ref_name == 'main'
    steps:
      - run: mq slot 1
`
	// Only the separately dispatched replay contributes a slot.
	replay := strings.Replace(replayWorkflow, "  replay:\n", "  replay:\n    if: github.ref == 'refs/heads/main'\n", 1)
	assertNoFindings(t, requiredWorkflow+chain, replay)

	for _, condition := range []string{
		"needs: build-inputs",
		"needs: build-inputs\n    if: always() && needs.build-inputs.result == 'skipped'",
		"needs: unit\n    if: needs.unit.result == 'success'",
		"needs: unit\n    if: needs.build-inputs.result == 'success'",
		"needs: missing\n    if: needs.missing.result == 'success'",
		"needs: check\n    if: needs.check.result == 'success'",
	} {
		t.Run(condition, func(t *testing.T) {
			source := requiredWorkflow + chain + "  check:\n    " + condition + "\n    timeout-minutes: 10\n"
			suite := parseFixture(t, "suite.yml", source)
			slot := parseFixture(t, "replay.yml", replayWorkflow)
			var rules []string
			for _, f := range check([]workflow{suite, slot}, []string{"Suite"}, nil) {
				if f.Location != "suite.yml:check" {
					t.Errorf("unexpected finding: %+v", f)
				}
				rules = append(rules, f.Rule)
			}
			if !slices.Equal(rules, []string{reportAlways, reportStart, junit, rerunIDs}) {
				t.Fatalf("findings for check: %v", rules)
			}
		})
	}
}

// A definite answer must hold for every concrete suffix of a batch ref.
func FuzzBatchRef(f *testing.F) {
	f.Add("abc", "mq/batch-abc")
	f.Add("abc", "MQ/")
	f.Add("abc", "main")
	f.Add("it's", "'s")
	f.Fuzz(func(t *testing.T, suffix, search string) {
		ref := "mq/batch-" + strings.ToLower(suffix)
		quoted := "'" + strings.ReplaceAll(search, "'", "''") + "'"
		search = strings.ToLower(search)
		for _, tc := range []struct {
			expr string
			want bool
		}{
			{"github.ref_name == " + quoted, ref == search},
			{"startsWith(github.ref_name, " + quoted + ")", strings.HasPrefix(ref, search)},
			{"contains(github.ref_name, " + quoted + ")", strings.Contains(ref, search)},
			{"endsWith(github.ref_name, " + quoted + ")", strings.HasSuffix(ref, search)},
		} {
			got := batchCondition(tc.expr, nil)
			if got != unknown && (got == isTrue) != tc.want {
				t.Errorf("%s gave %v, want %t for %q", tc.expr, got, tc.want, ref)
			}
		}
	})
}
