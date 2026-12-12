package actions

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/millstonehq/mergequeue/internal/core"
)

func slotBranch(key string, index int) (string, error) {
	if len(key) < 16 || index < 0 {
		return "", errors.New("invalid replay slot")
	}
	if _, err := hex.DecodeString(key); err != nil {
		return "", errors.New("invalid batch key")
	}
	return fmt.Sprintf("mq/slot-%s-%d", key[:16], index), nil
}

// ReplaySlot dispatches the original workflow on the slot's commit and reads
// the named job. An empty result leaves the slot undecided.
func (a *Actions) ReplaySlot(ctx context.Context, key string, index int, commit, workflow, name string) (_ core.TestResult, err error) {
	branch, err := slotBranch(key, index)
	if err != nil {
		return "", err
	}
	if err := a.api.CreateBranch(ctx, branch, commit); err != nil {
		return "", err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = errors.Join(err, a.api.DeleteBranch(cleanup, branch))
	}()
	query := url.Values{"event": {"workflow_dispatch"}, "branch": {branch}, "head_sha": {commit}, "per_page": {"100"}}
	endpoint := workflowPath(workflow) + "/runs?" + query.Encode()
	dispatched := false
	for {
		var run workflowRun
		err := a.eachRun(ctx, endpoint, func(candidate workflowRun) bool {
			if candidate.Branch != branch || candidate.Head != commit {
				return true
			}
			run = candidate
			return false
		})
		if err != nil {
			return "", err
		}
		if run.Status == "completed" {
			if run.Conclusion == "cancelled" || run.Conclusion == "skipped" {
				return "", nil
			}
			jobs, err := a.jobs(ctx, run.ID)
			if err != nil {
				return "", err
			}
			for _, job := range jobs {
				if job.Name == name && job.Status == "completed" {
					switch job.Conclusion {
					case "success":
						return core.TestPass, nil
					case "failure":
						return core.TestFail, nil
					}
				}
			}
			return "", nil
		}
		if run.ID == 0 && !dispatched {
			if err := a.dispatch(ctx, workflow, branch, nil); err != nil {
				return "", err
			}
			dispatched = true
		}
		if err := a.waitForSlot(ctx); err != nil {
			return "", err
		}
	}
}

func (a *Actions) waitForSlot(ctx context.Context) error {
	if a.cfg.Sleep != nil {
		return a.cfg.Sleep(ctx, 10*time.Second)
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
