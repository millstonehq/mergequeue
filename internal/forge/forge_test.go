package forge

import (
	"reflect"
	"slices"
	"testing"
)

// TestForgeHasNoMergeCall pins the default forge capability (DESIGN.md guarantee 1).
// FastForward is its only write to main. API landing uses the separate MemberMerger capability.
func TestForgeHasNoMergeCall(t *testing.T) {
	want := []string{
		"BuildBatch", "BuildCandidate", "Changes", "Close", "Comment", "Contains", "DeleteBranches", "FastForward", "Main",
		"ReadRecord", "Readiness", "RemoveLabel", "SetStatus", "Tree", "UpsertIssue", "WriteRecord",
	}
	typ := reflect.TypeFor[Forge]()
	var got []string
	for i := range typ.NumMethod() {
		got = append(got, typ.Method(i).Name)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("forge.Forge methods = %v, want %v", got, want)
	}
}
