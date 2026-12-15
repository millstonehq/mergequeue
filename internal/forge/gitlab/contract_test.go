//go:build contract

package gitlab

import (
	"context"
	"testing"

	"github.com/millstonehq/mergequeue/internal/contract"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
	sdk "gitlab.com/gitlab-org/api/client-go"
)

func contractForge(t *testing.T, g contract.GitLab, base string) *Forge {
	f, err := New(Config{Project: g.Project, BaseURL: g.URL, BaseBranch: base, Token: g.Token, PushToken: g.Token, Dir: t.TempDir(), Label: "contract", RequiredJobs: []string{"contract"}})
	contract.Check(t, err)
	return f
}

func TestContractRecord(t *testing.T) {
	g := contract.Project(t)
	contract.Record(t, contractForge(t, g, stateBranch), func() { g.Cleanup(t, stateBranch) })
}

func TestContractMerge(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Merge, forge.Squash} {
		t.Run(string(method), func(t *testing.T) {
			t.Parallel()
			g := contract.Project(t)
			prefix := "contract/" + contract.Key() + "/"
			base, head := prefix+"base", prefix+"head"
			f := contractForge(t, g, base)
			_, _, err := g.API.Branches.CreateBranch(g.Project, &sdk.CreateBranchOptions{Branch: &base, Ref: &g.Start})
			contract.Check(t, err)
			g.Cleanup(t, base)
			change := g.Commit(t, head, prefix+"file", "change")
			sibling := g.Commit(t, prefix+"other", prefix+"file", "conflict")
			mr, _, err := g.API.MergeRequests.CreateMergeRequest(g.Project, &sdk.CreateMergeRequestOptions{SourceBranch: &head, TargetBranch: &base, Title: &prefix})
			contract.Check(t, err)
			state := func() string {
				m, _, err := g.API.MergeRequests.GetMergeRequest(g.Project, mr.IID, nil)
				contract.Check(t, err)
				return m.State
			}
			id := int(mr.IID)
			t.Cleanup(func() {
				if state() == "opened" {
					contract.Check(t, f.Close(context.Background(), id))
				}
			})
			contract.Forge(t, f, method, machine.Member{ID: id, Head: change}, sibling, func(branch string) { g.Cleanup(t, branch) }, func() bool { return state() == "merged" })
		})
	}
}
