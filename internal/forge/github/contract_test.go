//go:build contract

package github

import (
	"context"
	"os"
	"testing"

	gh "github.com/google/go-github/v93/github"
	"github.com/millstonehq/mergequeue/internal/contract"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

func contractForge(t *testing.T, base string) *Forge {
	contract.Env(t, "MQ_GITHUB_REPO", "MQ_GITHUB_TOKEN")
	token := os.Getenv("MQ_GITHUB_TOKEN")
	f, err := New(ForgeConfig{Repository: os.Getenv("MQ_GITHUB_REPO"), BaseBranch: base, Label: "contract", Token: token, PushToken: token})
	contract.Check(t, err)
	return f
}

func TestContractRecord(t *testing.T) {
	f := contractForge(t, stateBranch)
	contract.Record(t, f, func() {
		t.Cleanup(func() { contract.Check(t, f.deleteBranch(context.Background(), stateBranch)) })
	})
}

func TestContractMerge(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Merge, forge.Squash} {
		t.Run(string(method), func(t *testing.T) {
			t.Parallel()
			prefix := "contract/" + contract.Key() + "/"
			base, head := prefix+"base", prefix+"head"
			f := contractForge(t, base)
			ctx := t.Context()
			cleanup := func(branch string) {
				t.Cleanup(func() {
					if err := f.deleteBranch(context.Background(), branch); err != nil {
						t.Error(err)
					}
				})
			}
			commit := func(content string, parents ...string) string {
				tree, _, err := f.api.Git.CreateTree(ctx, f.owner, f.repo, "", []*gh.TreeEntry{{Path: gh.Ptr("file"), Mode: gh.Ptr("100644"), Type: gh.Ptr("blob"), Content: &content}})
				contract.Check(t, err)
				sha, err := f.commit(ctx, tree.GetSHA(), parents, prefix+content, nil, nil)
				contract.Check(t, err)
				return sha
			}
			root := commit("root")
			change := commit("change", root)
			sibling := commit("conflict", root)
			for branch, sha := range map[string]string{base: root, head: change} {
				contract.Check(t, f.setBranch(ctx, branch, sha))
				cleanup(branch)
			}
			pr, _, err := f.api.PullRequests.Create(ctx, f.owner, f.repo, gh.CreatePullRequest{Base: base, Head: head, Title: &prefix})
			contract.Check(t, err)
			id := pr.GetNumber()
			read := func(ctx context.Context) *gh.PullRequest {
				p, _, err := f.api.PullRequests.Get(ctx, f.owner, f.repo, id)
				contract.Check(t, err)
				return p
			}
			t.Cleanup(func() {
				ctx := context.Background()
				if read(ctx).GetState() == "open" {
					contract.Check(t, f.Close(ctx, id))
				}
			})
			contract.Forge(t, f, method, machine.Member{ID: id, Head: change}, sibling, cleanup, func() bool { return read(ctx).GetMerged() })
		})
	}
}
