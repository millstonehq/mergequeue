//go:build contract

package github

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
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

type contractPR struct {
	f          *Forge
	member     machine.Member
	root, head string
	commit     func(string, ...string) string
	cleanup    func(string)
	read       func(context.Context) *gh.PullRequest
}

func newContractPR(t *testing.T) contractPR {
	t.Helper()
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

	return contractPR{f: f, member: machine.Member{ID: id, Head: change}, root: root, head: head, commit: commit, cleanup: cleanup, read: read}
}

func TestContractMerge(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Merge, forge.Squash} {
		t.Run(string(method), func(t *testing.T) {
			t.Parallel()
			p := newContractPR(t)
			sibling := p.commit("conflict", p.root)
			contract.Forge(t, p.f, method, p.member, sibling, p.cleanup, func() bool { return p.read(t.Context()).GetMerged() })
		})
	}
}

type readOnlyTransport struct{ t *testing.T }

func (r readOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		r.t.Errorf("checkOnly attempted %s %s", req.Method, req.URL.Path)
		return nil, errors.New("unexpected write")
	}
	return http.DefaultTransport.RoundTrip(req)
}

func TestContractLandMember(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Merge, forge.Squash} {
		t.Run(string(method), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			p := newContractPR(t)
			f, m := p.f, p.member
			_, _, err := f.api.Issues.AddLabelsToIssue(ctx, f.owner, f.repo, m.ID, []string{f.cfg.Label})
			contract.Check(t, err)
			current := p.commit("updated", m.Head)
			contract.Check(t, f.setBranch(ctx, p.head, current))
			if merged, err := f.LandMember(ctx, m, method, false); merged || !errors.Is(err, forge.ErrMergeRefused) {
				t.Fatalf("stale head: merged=%v, err=%v", merged, err)
			}
			pr := p.read(ctx)
			if pr.GetState() != "open" || pr.GetMerged() || pr.GetHead().GetSHA() != current || !hasLabel(pr, f.cfg.Label) {
				t.Fatalf("after refusal: state=%s merged=%v head=%s want open, queued PR at %s", pr.GetState(), pr.GetMerged(), pr.GetHead().GetSHA(), current)
			}

			m.Head = current
			merged, err := f.LandMember(ctx, m, method, false)
			contract.Check(t, err)
			pr = p.read(ctx)
			if !merged || !pr.GetMerged() {
				t.Fatalf("LandMember merged=%v, GitHub merged=%v", merged, pr.GetMerged())
			}
			base, err := f.Main(ctx)
			contract.Check(t, err)
			landed, _, err := f.api.Git.GetCommit(ctx, f.owner, f.repo, base)
			contract.Check(t, err)
			head, _, err := f.api.Git.GetCommit(ctx, f.owner, f.repo, current)
			contract.Check(t, err)
			want := []string{p.root}
			if method == forge.Merge {
				want = append(want, current)
			}
			var parents []string
			for _, parent := range landed.Parents {
				parents = append(parents, parent.GetSHA())
			}
			if !slices.Equal(parents, want) || landed.GetTree().GetSHA() != head.GetTree().GetSHA() {
				t.Fatalf("base %s: parents=%v tree=%s, want parents=%v tree=%s", base, parents, landed.GetTree().GetSHA(), want, head.GetTree().GetSHA())
			}

			cfg := f.cfg
			cfg.HTTPClient = &http.Client{Transport: readOnlyTransport{t}}
			reader, err := New(cfg)
			contract.Check(t, err)
			merged, err = reader.LandMember(ctx, m, method, true)
			contract.Check(t, err)
			if !merged {
				t.Fatal("checkOnly missed merged PR")
			}
		})
	}
}
