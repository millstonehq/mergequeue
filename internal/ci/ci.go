// Package ci is the interface to the CI system. Only GitHub Actions is implemented.
package ci

import (
	"context"

	"github.com/millstonehq/mergequeue/internal/machine"
)

// Job is one failed job of a required run, final attempt. RunID, Attempt and Name locate the
// job's report in the store: reports/<RunID>/<Attempt>/<Name>/.
type Job struct {
	Workflow string `json:"workflow"`
	RunID    string `json:"run_id"`
	Attempt  int    `json:"attempt"`
	Name     string `json:"name"`
}

// Runs is the combined state of the required workflows on one commit.
type Runs struct {
	// RunNone: no required workflow has a run. A Runs returned with an error is RunUnknown. RunRunning: any is queued or running, or one has
	// no run yet. RunPassed: every required workflow's newest run succeeded. RunFailed: every
	// one finished and any did not succeed (failed, cancelled, timed out).
	State  machine.RunState
	Failed []Job
	URL    string // a link for the PR status: the first failed run, else the first run
}

// Replay is the replay run for one batch attempt.
type Replay struct {
	State machine.RunState // RunPassed and RunFailed both mean finished
	URL   string
}

type CI interface {
	// Runs reads the required workflows' newest runs for head.
	Runs(ctx context.Context, head string) (Runs, error)
	// StartReplay dispatches the replay workflow from the base branch with the batch key, the
	// commits (main, then one per member) and the failed jobs, unless a replay for key and
	// head exists.
	StartReplay(ctx context.Context, key, head string, commits []string, failed []Job) error
	// Replay reads the replay run for key and head.
	Replay(ctx context.Context, key, head string) (Replay, error)

	// Reporting and cleanup: errors never stop a tick.
	Cancel(ctx context.Context, head string) error
	// Redispatch starts the tick workflow again on the base branch.
	Redispatch(ctx context.Context) error
}
