//go:build contract

package contract

import (
	"net/http"
	"os"
	"testing"

	"github.com/millstonehq/mergequeue/internal/gitlabclient"
	sdk "gitlab.com/gitlab-org/api/client-go"
)

type GitLab struct {
	API                        *sdk.Client
	Project, URL, Token, Start string
}

func Project(t *testing.T) GitLab {
	Env(t, "MQ_GITLAB_PROJECT", "MQ_GITLAB_URL", "MQ_GITLAB_TOKEN")
	g := GitLab{Project: os.Getenv("MQ_GITLAB_PROJECT"), URL: os.Getenv("MQ_GITLAB_URL"), Token: os.Getenv("MQ_GITLAB_TOKEN")}
	api, err := gitlabclient.New(g.URL, g.Token, nil)
	Check(t, err)
	g.API = api
	p, _, err := api.Projects.GetProject(g.Project, nil)
	Check(t, err)
	b, _, err := api.Branches.GetBranch(g.Project, p.DefaultBranch)
	Check(t, err)
	g.Start = b.Commit.ID
	return g
}

func (g GitLab) Cleanup(t *testing.T, branch string) {
	t.Cleanup(func() {
		resp, err := g.API.Branches.DeleteBranch(g.Project, branch)
		if err != nil && (resp == nil || resp.StatusCode != http.StatusNotFound) {
			t.Error(err)
		}
	})
}

func (g GitLab) Commit(t *testing.T, branch, path, body string) string {
	c, _, err := g.API.Commits.CreateCommit(g.Project, &sdk.CreateCommitOptions{
		Branch: &branch, StartSHA: &g.Start, CommitMessage: &branch,
		Actions: []*sdk.CommitActionOptions{{Action: sdk.Ptr(sdk.FileActionValue("create")), FilePath: &path, Content: &body}},
	})
	Check(t, err)
	g.Cleanup(t, branch)
	return c.ID
}
