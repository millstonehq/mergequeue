package forge

import (
	"reflect"
	"slices"
	"testing"
)

// TestForgeHasNoMergeCall pins the interface's method set (DESIGN.md guarantee 1): the only
// write to main is FastForward from the batch's base to its tested head. A method that could
// merge, push or update main another way fails this test, and adding one means changing
// DESIGN.md and this list together.
func TestForgeHasNoMergeCall(t *testing.T) {
	want := []string{
		"BuildBatch", "BuildCandidate", "Changes", "Close", "Comment", "Contains", "DeleteBranches", "FastForward", "Main",
		"ReadRecord", "RemoveLabel", "SetStatus", "Tree", "UpsertIssue", "WriteRecord",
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
