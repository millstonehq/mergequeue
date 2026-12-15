//go:build contract

package actions

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	gh "github.com/google/go-github/v93/github"
	"github.com/millstonehq/mergequeue/internal/contract"
	"github.com/millstonehq/mergequeue/internal/machine"
)

// The default branch registers contract.yml for dispatch. Only the batch ref
// carries the push trigger, and dispatch needs no runner. Give push runs
// the required workflow name even when the API reports run-name as name.
const workflow = `name: contract
run-name: ${{ github.event_name == 'push' && 'contract' || format('mq replay {0}', inputs.head) }}
on:
  push:
    branches: ['mq/batch-*']
  workflow_dispatch:
    inputs:
      key: {type: string}
      head: {type: string}
      commits: {type: string}
      jobs: {type: string}
permissions: {}
jobs:
  contract:
    if: github.event_name == 'push'
    runs-on: %q
    steps:
      - run: echo contract
`

func TestContractActions(t *testing.T) {
	t.Parallel()
	contract.Env(t, "MQ_GITHUB_REPO", "MQ_GITHUB_TOKEN", "MQ_RUNNER")
	ctx := t.Context()
	key := contract.Key()
	branch := machine.BatchBranch(key)
	repo, token := os.Getenv("MQ_GITHUB_REPO"), os.Getenv("MQ_GITHUB_TOKEN")
	a, err := New(Config{Repository: repo, Token: token, BaseBranch: branch, Required: []string{"contract"}, ReplayWorkflow: "contract.yml", TickWorkflow: "contract.yml"})
	contract.Check(t, err)
	owner, name, _ := strings.Cut(repo, "/")
	api, err := gh.NewClient(gh.WithAuthToken(token))
	contract.Check(t, err)
	tree, _, err := api.Git.CreateTree(ctx, owner, name, "", []*gh.TreeEntry{{Path: gh.Ptr(".github/workflows/contract.yml"), Mode: gh.Ptr("100644"), Type: gh.Ptr("blob"), Content: gh.Ptr(fmt.Sprintf(workflow, os.Getenv("MQ_RUNNER")))}})
	contract.Check(t, err)
	commit, _, err := api.Git.CreateCommit(ctx, owner, name, gh.Commit{Tree: &gh.Tree{SHA: tree.SHA}, Message: &key}, nil)
	contract.Check(t, err)
	head := commit.GetSHA()
	_, _, err = api.Git.CreateRef(ctx, owner, name, gh.CreateRef{Ref: "refs/heads/" + branch, SHA: head})
	contract.Check(t, err)
	t.Cleanup(func() {
		_, err := api.Git.DeleteRef(context.Background(), owner, name, "heads/"+branch)
		contract.Check(t, err)
	})
	contract.Passed(t, a, head)
	runs, err := a.runsFor(ctx, head)
	contract.Check(t, err)
	run := a.newestRequired(runs)["contract"]
	if run.HeadBranch != branch || run.Event != "push" || run.Conclusion != "success" {
		t.Fatalf("unexpected run: %+v", run)
	}
	contract.Check(t, a.StartReplay(ctx, key, head, []string{head}, nil))
}
