package tick

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/machine"
)

var update = flag.Bool("update", false, "rewrite testdata/calls-without-ignore.golden")

// TestEmptyIgnoreMakesSameCalls: with no [ignore] paths, a tick makes the forge and CI calls
// and writes the record bytes it made before [ignore] paths existed. The golden file was
// captured from that version.
func TestEmptyIgnoreMakesSameCalls(t *testing.T) {
	var log strings.Builder
	flows := []struct {
		name string
		run  func(h *fakeHub, q Queue, now *time.Time)
	}{
		{"batch merges", func(h *fakeHub, q Queue, now *time.Time) { run(t, q, now, 20) }},
		{"culprit removed", func(h *fakeHub, q Queue, now *time.Time) {
			h.failed["m0+1+2"] = true
			h.verdict = func(string) ([]string, []map[string]machine.TestResult) {
				return []string{"t"}, []map[string]machine.TestResult{{"t": machine.Pass}, {"t": machine.Pass}, {"t": machine.Fail}}
			}
			run(t, q, now, 30)
		}},
		{"main moves mid-batch", func(h *fakeHub, q Queue, now *time.Time) {
			run(t, q, now, 1)
			h.push("person", "src/person.go")
			run(t, q, now, 20)
		}},
	}
	for _, f := range flows {
		h, now := twoPRs(), t0
		f.run(h, queue(h, nil, nil), &now)
		log.WriteString("== " + f.name + "\n" + aliasKeys(strings.Join(h.calls, "\n")) + "\n")
	}
	const golden = "testdata/calls-without-ignore.golden"
	if *update {
		if err := os.WriteFile(golden, []byte(log.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got := log.String(); got != string(want) {
		t.Fatalf("calls differ from %s; run with -update only with an oracle for the change\n%s", golden, firstDiff(got, string(want)))
	}
}

// aliasKeys replaces each batch key with key#n, numbered by first appearance, so the golden
// keeps which records share a key without carrying 64-hex strings.
func aliasKeys(s string) string {
	seen := map[string]string{}
	return regexp.MustCompile(`[0-9a-f]{64}`).ReplaceAllStringFunc(s, func(k string) string {
		if _, ok := seen[k]; !ok {
			seen[k] = fmt.Sprintf("key#%d", len(seen)+1)
		}
		return seen[k]
	})
}

func firstDiff(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range min(len(g), len(w)) {
		if g[i] != w[i] {
			return "got  " + g[i] + "\nwant " + w[i]
		}
	}
	return "lengths differ"
}
