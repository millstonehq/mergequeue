package github

import (
	"errors"
	"maps"
	"testing"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

func TestMergeMember(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Squash, forge.Merge, forge.Rebase} {
		t.Run(string(method), func(t *testing.T) {
			h := newFake(t)
			h.pulls[1] = &fakePull{Number: 1, Title: "Update", Body: "Details", Head: "head", Base: "main", State: "open", Labels: []string{"queue"}}
			f := h.forge(t, "lint")
			ctx := t.Context()
			m := machine.Member{ID: 1, Head: "previous"}
			if _, err := f.LandMember(ctx, m, method, false); !errors.Is(err, forge.ErrMergeRefused) {
				t.Fatalf("stale head: %v", err)
			}
			m.Head = "head"
			h.conflicts[m.Head] = true
			if _, err := f.LandMember(ctx, m, method, false); err == nil || errors.Is(err, forge.ErrMergeRefused) {
				t.Fatalf("transient failure: %v", err)
			}
			delete(h.conflicts, m.Head)
			if _, err := f.LandMember(ctx, m, method, false); err != nil {
				t.Fatal(err)
			}
			if merged, err := f.LandMember(ctx, m, method, true); err != nil || !merged {
				t.Fatalf("resume: merged %v, error %v", merged, err)
			}
			var writes []fakeRequest
			for _, r := range h.requests {
				if r.Method == "PUT" {
					writes = append(writes, r)
				}
			}
			if len(writes) != 3 {
				t.Fatalf("merge writes: %+v", writes)
			}
			last := writes[2]
			want := map[string]any{"sha": "head", "merge_method": string(method), "commit_title": "Update (#1)", "commit_message": "Details"}
			if last.Token != pushToken || !maps.Equal(last.Body, want) {
				t.Fatalf("merge request body: %v", last.Body)
			}
		})
	}
}
