package ignore

import "testing"

func mustNew(t *testing.T, patterns ...string) Set {
	t.Helper()
	s, err := New(patterns)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMatchesLeafPathsOnly(t *testing.T) {
	s := mustNew(t, "deploy/**/x.yaml")
	if !s.Matches("deploy/a/x.yaml") {
		t.Error("deploy/a/x.yaml not matched")
	}
	// A directory named like an ignored file does not make the files inside it ignored.
	if s.Matches("deploy/a/x.yaml/inner") {
		t.Error("a file inside a directory named x.yaml matched")
	}
}

func TestStarDoesNotCrossSlash(t *testing.T) {
	s := mustNew(t, "pins/*.yaml")
	if !s.Matches("pins/a.yaml") {
		t.Error("pins/a.yaml not matched")
	}
	if s.Matches("pins/sub/a.yaml") {
		t.Error("* crossed a slash")
	}
}

func TestEmpty(t *testing.T) {
	for _, s := range []Set{{}, mustNew(t)} {
		if !s.Empty() {
			t.Error("a set without patterns is not empty")
		}
		if s.Matches("anything") {
			t.Error("an empty set matched a path")
		}
	}
	if mustNew(t, "a").Empty() {
		t.Error("a set with a pattern is empty")
	}
}

func TestInvalidPatternRejected(t *testing.T) {
	if _, err := New([]string{"ok/**", "bad/[a"}); err == nil {
		t.Fatal("bad/[a accepted")
	}
	if _, err := New([]string{""}); err == nil {
		t.Fatal("an empty pattern accepted")
	}
}
