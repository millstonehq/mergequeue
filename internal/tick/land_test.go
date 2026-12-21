package tick

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/ignore"
	"github.com/millstonehq/mergequeue/internal/machine"
)

type mergeAPI func(context.Context, machine.Member, forge.MergeMethod, bool) (bool, error)

func (m mergeAPI) LandMember(ctx context.Context, member machine.Member, method forge.MergeMethod, checkOnly bool) (bool, error) {
	return m(ctx, member, method, checkOnly)
}

func TestAPILanding(t *testing.T) {
	for _, tc := range []struct {
		name, between, want string
		refused, expired    bool
	}{
		{name: "resume", want: "merged"},
		{name: "verify finished batch after expiry", want: "merged", expired: true},
		{name: "ignore main move", between: "pins/a.txt", want: "merged"},
		{name: "report main move", between: "src/base.go", want: "merged; main differs"},
		{name: "exclude refusal and requeue suffix", refused: true, want: "forge refused to merge #2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := twoPRs()
			q := queue(h, nil, nil)
			q.Config.LandViaAPI = true
			head := "m0+1+2"
			if tc.refused {
				q.Config.MaxBatch = 3
				h.changes = append(h.changes, machine.Change{ID: 3, Head: "c", LabeledAt: t0, Readiness: machine.Readiness{State: machine.Ready}})
				head += "+3"
			}
			q.Ignore, _ = ignore.New([]string{"pins/**"})
			var calls, writes []int
			q.Merger = mergeAPI(func(_ context.Context, m machine.Member, _ forge.MergeMethod, checkOnly bool) (bool, error) {
				calls = append(calls, m.ID)
				if slices.Contains(writes, m.ID) {
					return true, nil
				}
				if checkOnly {
					t.Fatal("unexpected expired test tick")
				}
				if m.ID == 2 {
					if tc.refused {
						return false, forge.ErrMergeRefused
					}
					if len(calls) == 2 && !tc.expired {
						return false, errors.New("the tick lost its connection after the first merge")
					}
				}
				writes = append(writes, m.ID)
				idx := slices.IndexFunc(h.changes, func(c machine.Change) bool {
					return c.ID == m.ID && c.Head == m.Head
				})
				if idx < 0 {
					t.Fatalf("merge request used an untested head: %+v", m)
				}
				h.changes = slices.Delete(h.changes, idx, idx+1)
				commit := fmt.Sprintf("api-%d", m.ID)
				h.push(commit)
				h.files[commit][fmt.Sprintf("src/%d.go", m.ID)] = m.Head
				if m.ID == 2 && tc.expired {
					return false, errors.New("the tick lost its connection after the last merge")
				}
				return true, nil
			})

			now := t0
			if res := run(t, q, &now, 1); res.Phase != machine.Testing {
				t.Fatalf("build result: %+v", res)
			}
			h.runs[head] = machine.RunPassed
			res := run(t, q, &now, 1)
			if !tc.refused {
				want := []int{1}
				if tc.expired {
					want = append(want, 2)
					now = now.Add(time.Hour)
				}
				if res.Phase != machine.Publishing || !slices.Equal(writes, want) {
					t.Fatalf("partial merge: result %+v, writes %v", res, writes)
				}
				if tc.between != "" {
					h.push("external", tc.between)
				}
				res = run(t, q, &now, 1)
			}
			if res.Phase != machine.Idle || !strings.HasPrefix(res.Reason, tc.want) || !strings.Contains(h.issue, tc.want) {
				t.Fatalf("last result %+v, issue %q", res, h.issue)
			}
			if h.candidates != 0 || (!tc.refused && len(h.comments) != 0) || slices.ContainsFunc(h.calls, func(call string) bool {
				return strings.HasPrefix(call, "FastForward ")
			}) {
				t.Fatalf("API publishing used push-mode effects: %v", h.calls)
			}
			if tc.refused {
				if !slices.Equal(writes, []int{1}) || len(h.changes) != 1 || h.changes[0].ID != 3 || !slices.Equal(calls, []int{1, 2}) {
					t.Fatalf("writes %v, queued %v", writes, h.changes)
				}
				rec, note := decode(h.records[h.state])
				if note != "" || len(rec.Excluded) != 2 || rec.Excluded[1].Reason != "merged" || rec.Excluded[2].Head != "b" || rec.Excluded[2].Reason != res.Reason {
					t.Fatalf("exclusions %v, note %q", rec.Excluded, note)
				}
				if len(h.comments) != 1 || !strings.Contains(h.comments[2], res.Reason) {
					t.Fatalf("refusal comments: %v", h.comments)
				}
				if res := run(t, q, &now, 1); res.Phase != machine.Testing {
					t.Fatalf("later member did not join a new batch: %+v", res)
				}
				rec, note = decode(h.records[h.state])
				if note != "" || !slices.Equal(rec.Members, []machine.Member{{ID: 3, Head: "c"}}) {
					t.Fatalf("next batch %v, note %q", rec.Members, note)
				}
				checkMerged(t, h, "a")
			} else if !slices.Equal(calls, []int{1, 2, 1, 2}) || !slices.Equal(writes, []int{1, 2}) {
				t.Fatalf("calls %v, writes %v", calls, writes)
			} else {
				checkMerged(t, h, "a", "b")
			}
		})
	}
}
