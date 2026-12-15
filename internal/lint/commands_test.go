package lint

import (
	"strings"
	"testing"
)

func TestShellCommands(t *testing.T) {
	const script = `
# mq report --start
cat <<'EXAMPLE'
mq report --junit ignored.xml
EXAMPLE
echo 'mq slot 1'
if test -e results; then
  command env TAG="$tag" ./bin/mq re"port" --junit='dir with spaces/*.xml' \
    --rerun="./tests --ids \"\$MQ_TEST_IDS_FILE\"" >report.log
fi
`
	calls := mqCommands(script)
	if len(calls) != 1 || len(calls[0]) != 3 {
		t.Fatalf("expected just the report inside the if, got %v", calls)
	}
	command, ok := shellLiteral(calls[0][0])
	if !ok || command != "report" {
		t.Fatalf("subcommand = %q, known=%v", command, ok)
	}
	got, ok := reportOptions(calls[0][1:])
	want := reportFlags{junit: "dir with spaces/*.xml", rerun: `./tests --ids "$MQ_TEST_IDS_FILE"`}
	if !ok || got != want {
		t.Fatalf("flags = %+v, known=%v, want %+v", got, ok, want)
	}
}

func TestIndeterminateReportArguments(t *testing.T) {
	for _, args := range []string{
		`--job=$name --rerun 'tests'`,
		`--junit '${{ format('}}', inputs.name) }}'`,
		`--rerun="$(printf '%s' 'tests')"`,
		`--junit reports/*.xml`,
		`--junit {a,b}.xml`,
		`--junit 'incomplete`,
		`--start=invalid`,
		`--rerun`,
	} {
		t.Run(args, func(t *testing.T) {
			head, _, _ := strings.Cut(requiredWorkflow, "    steps:")
			workflow := head + "    steps:\n      - if: always()\n        run: |\n          mq report " + args + "\n"
			assertNoFindings(t, workflow, replayWorkflow)
		})
	}
}
