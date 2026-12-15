package machine

import (
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// Step is pure, so the record history alone determines every decision (DESIGN.md
// guarantee 5). Any import outside the standard library could bring I/O in.
func TestMachineImportsOnlyStdlib(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(strings.Split(path, "/")[0], ".") || slices.Contains([]string{"os", "net", "net/http", "io/fs", "time/tzdata"}, path) {
				t.Errorf("%s imports %s", name, path)
			}
		}
	}
}

// The effects are a closed set (DESIGN.md "A tick"); adding one changes this test and the
// design together.
func TestEffects(t *testing.T) {
	want := []EffectKind{DoBuild, StartReplay, FastForward, LandMembers, DoCandidate}
	if !slices.Equal(Effects, want) {
		t.Fatalf("Effects = %v, want %v", Effects, want)
	}
}

// TestEveryAttemptIsANewKey: a batch tried again after its exclusion is lifted must not be
// judged by the runs and replay of the earlier attempt, which are found by the batch head.
func TestEveryAttemptIsANewKey(t *testing.T) {
	members := []Member{{1, "a"}, {2, "b"}}
	t0 := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	if BatchKey("m", members, t0) == BatchKey("m", members, t0.Add(time.Minute)) {
		t.Fatal("two attempts of one batch got the same key")
	}
	if BatchKey("m", members, t0) != BatchKey("m", members, t0.In(time.FixedZone("x", 3600))) {
		t.Fatal("the key depends on the time zone")
	}
}
