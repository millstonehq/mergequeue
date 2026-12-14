package forge

import (
	"math/rand"
	"reflect"
	"slices"
	"testing"
	"testing/quick"

	"github.com/millstonehq/mergequeue/internal/ignore"
)

func blob(path, sha string) Entry { return Entry{Path: path, Mode: "100644", Type: "blob", SHA: sha} }

func paths(diffs []Difference) []string {
	var out []string
	for _, d := range diffs {
		out = append(out, d.Path)
	}
	return out
}

func pins(t *testing.T) ignore.Set {
	t.Helper()
	s, err := ignore.New([]string{"pins/**"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRenameReportsBothPaths(t *testing.T) {
	d := Diff([]Entry{blob("pins/a", "1"), blob("src/x", "2")}, []Entry{blob("src/a", "1"), blob("src/x", "2")})
	if got := paths(d); !slices.Equal(got, []string{"pins/a", "src/a"}) {
		t.Fatalf("paths %v", got)
	}
	if OnlyIgnored(d, pins(t)) {
		t.Fatal("a rename out of an ignored path counts as ignorable")
	}
}

func TestModeChangeIsStructural(t *testing.T) {
	exec := blob("pins/a", "1")
	exec.Mode = "100755"
	d := Diff([]Entry{blob("pins/a", "1")}, []Entry{exec})
	if len(d) != 1 || !d[0].Structural || OnlyIgnored(d, pins(t)) {
		t.Fatalf("diff %+v", d)
	}
}

func TestFileBecomesDirectory(t *testing.T) {
	d := Diff([]Entry{blob("pins/a", "1")}, []Entry{blob("pins/a/b", "1")})
	if len(d) != 2 || !d[0].Structural || OnlyIgnored(d, pins(t)) {
		t.Fatalf("diff %+v", d)
	}
	// And the reverse.
	d = Diff([]Entry{blob("pins/a/b", "1")}, []Entry{blob("pins/a", "1")})
	if OnlyIgnored(d, pins(t)) {
		t.Fatalf("diff %+v", d)
	}
}

func TestSubmoduleIsStructural(t *testing.T) {
	sub := func(sha string) Entry { return Entry{Path: "pins/m", Mode: "160000", Type: "commit", SHA: sha} }
	for _, c := range []struct {
		name string
		a, b []Entry
	}{
		{"moved", []Entry{sub("1")}, []Entry{sub("2")}},
		{"added", nil, []Entry{sub("1")}},
		{"removed", []Entry{sub("1")}, nil},
		{"replaced a file", []Entry{blob("pins/m", "1")}, []Entry{sub("1")}},
	} {
		if d := Diff(c.a, c.b); len(d) != 1 || !d[0].Structural || OnlyIgnored(d, pins(t)) {
			t.Errorf("%s: diff %+v", c.name, d)
		}
	}
}

func TestAddAndDeleteOfIgnoredLeafAreIgnorable(t *testing.T) {
	d := Diff([]Entry{blob("pins/old", "1"), blob("src/x", "2")}, []Entry{blob("pins/new", "3"), blob("src/x", "2")})
	if len(d) != 2 || !OnlyIgnored(d, pins(t)) {
		t.Fatalf("diff %+v", d)
	}
}

func TestEmptySetIgnoresNothing(t *testing.T) {
	if OnlyIgnored(nil, ignore.Set{}) {
		t.Fatal("an empty set reports trees as matching")
	}
}

// tree is a generated leaf listing over a small path space, so generated pairs share paths.
type tree []Entry

func (tree) Generate(r *rand.Rand, _ int) reflect.Value {
	names := []string{"a", "b", "a/c", "a/d", "pins/x", "pins/y", "pins/x/z"}
	var t tree
	for _, name := range names {
		if r.Intn(2) == 0 {
			continue
		}
		e := blob(name, []string{"1", "2"}[r.Intn(2)])
		switch r.Intn(6) {
		case 0:
			e.Mode = "100755"
		case 1:
			e.Mode, e.Type = "160000", "commit"
		}
		t = append(t, e)
	}
	return reflect.ValueOf(t)
}

func TestDiffProperties(t *testing.T) {
	property := func(a, b tree) bool {
		if len(Diff(a, a)) != 0 {
			return false
		}
		ab, ba := Diff(a, b), Diff(b, a)
		if !slices.Equal(paths(ab), paths(ba)) {
			return false
		}
		// Taking b's leaf at every differing path turns a into b.
		applied := index(a)
		right := index(b)
		for _, d := range ab {
			if e, ok := right[d.Path]; ok {
				applied[d.Path] = e
			} else {
				delete(applied, d.Path)
			}
		}
		return reflect.DeepEqual(applied, right)
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 2000}); err != nil {
		t.Fatal(err)
	}
}
