package gitlab

import (
	"errors"
	"maps"
	"net/http"
	"testing"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

func TestMergeMember(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Squash, forge.Merge, forge.Rebase} {
		t.Run(string(method), func(t *testing.T) {
			h := newFake(t)
			read, write := "GET /merge_requests/1", "PUT /merge_requests/1/merge"
			open := object{"iid": 1, "state": "opened", "target_branch": "main", "labels": []string{"queue"}}
			merged := object{"iid": 1, "state": "merged", "target_branch": "main"}
			h.on(read, reply{body: open}, reply{body: open}, reply{body: open}, reply{body: merged})
			h.on(write, reply{status: http.StatusConflict}, reply{status: http.StatusTooManyRequests}, reply{body: merged})
			f := restForge(t, h)
			member := machine.Member{ID: 1, Head: head}
			if _, err := f.LandMember(t.Context(), member, method, false); !errors.Is(err, forge.ErrMergeRefused) {
				t.Fatalf("head conflict: %v", err)
			}
			if _, err := f.LandMember(t.Context(), member, method, false); err == nil || errors.Is(err, forge.ErrMergeRefused) {
				t.Fatalf("transient rate limit: %v", err)
			}
			for range 2 {
				if _, err := f.LandMember(t.Context(), member, method, false); err != nil {
					t.Fatal(err)
				}
			}
			if h.count(write) != 3 {
				t.Fatalf("merge called %d times, want 3", h.count(write))
			}
			want := map[string]any{"sha": head, "squash": method == forge.Squash}
			if !maps.Equal(h.bodies[write], want) {
				t.Fatalf("merge body = %v, want %v", h.bodies[write], want)
			}
		})
	}
}
