// Package ci is the interface to the CI system: GitHub Actions or GitLab CI.
package ci

import (
	"context"

	"github.com/millstonehq/mergequeue/internal/core"
)

// Job is one job of a finished run, final attempt. RunID, Attempt and Name locate the job's
// report: store.ReportPrefix + "<RunID>/<Attempt>/<Name>/". Job names are unique within one
// workflow run or pipeline.
type Job struct {
	ID          string
	Workflow    string // workflow name (GitHub Actions) or pipeline name (GitLab CI)
	WorkflowRef string // dispatchable workflow filename, when supported
	RunID       string // the workflow run or pipeline that ran this attempt
	Attempt     int    // run attempt (GitHub Actions) or job retry count + 1 (GitLab CI)
	Name        string
	Passed      bool
}

// CI starts and reads runs. Start is safe to repeat: it starts nothing when a run for the
// same ref and inputs already exists.
type CI interface {
	// Redispatch schedules a successor tick on the base branch.
	Redispatch(ctx context.Context) error
	// StartBatch dispatches the configured batch workflows on the batch branch. With none
	// configured it does nothing: the branch push started the runs.
	StartBatch(ctx context.Context, b *core.Batch) error
	// BatchRun combines every run started for the batch head SHA into one Run, or returns
	// nil when none has started. It runs while any runs and passes only when all passed.
	BatchRun(ctx context.Context, b *core.Batch) (*core.Run, error)
	// StartReplay starts the replay pipeline for a failed batch run.
	StartReplay(ctx context.Context, b *core.Batch, run *core.Run) error
	// ReplayRun returns the replay run started for run, or nil.
	ReplayRun(ctx context.Context, b *core.Batch, run *core.Run) (*core.Run, error)
	// Jobs lists a finished run's jobs, final attempt of each.
	Jobs(ctx context.Context, run *core.Run) ([]Job, error)
	// RecentBatchDurations returns the durations of up to n most recent completed batch
	// runs, first attempt, start to finish.
	RecentBatchDurations(ctx context.Context, n int) ([]int64, error)
}
