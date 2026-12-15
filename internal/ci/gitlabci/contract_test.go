//go:build contract

package gitlabci

import (
	"testing"

	"github.com/millstonehq/mergequeue/internal/contract"
	"github.com/millstonehq/mergequeue/internal/machine"
)

// Use a dedicated initialized project without a CI file.
func TestContractGitLabCI(t *testing.T) {
	t.Parallel()
	g := contract.Project(t)
	ctx := t.Context()
	key := contract.Key()
	branch := machine.BatchBranch(key)
	c, err := New(Config{Project: g.Project, BaseURL: g.URL, Token: g.Token, BaseBranch: branch, Required: []string{"contract"}, TickMarker: "contract"})
	contract.Check(t, err)
	head := g.Commit(t, branch, ".gitlab-ci.yml", `workflow:
  name: "$MQ_REPLAY_NAME"
contract:
  script:
    - echo contract
`)
	contract.Passed(t, c, head)
	b, err := c.readBatch(ctx, head)
	contract.Check(t, err)
	if b.Ref != branch || len(b.jobs) != 1 {
		t.Fatalf("unexpected batch %s with %d jobs", b.Ref, len(b.jobs))
	}
	contract.Check(t, c.StartReplay(ctx, key, head, []string{g.Start, head}, nil))
}
