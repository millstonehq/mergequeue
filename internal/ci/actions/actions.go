// Package actions implements the GitHub Actions CI adapter.
package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/core"
	"github.com/millstonehq/mergequeue/internal/forge/github"
)

type Config struct {
	github.Config
	BatchWorkflows []string
	ReplayWorkflow string
	TickWorkflow   string
	BaseBranch     string
}

type Actions struct {
	api *github.Client
	cfg Config
}

var _ ci.CI = (*Actions)(nil)

func New(cfg Config) (*Actions, error) {
	api, err := github.NewClient(cfg.Config)
	if err != nil {
		return nil, err
	}
	return &Actions{api: api, cfg: cfg}, nil
}

type workflowRun struct {
	ID           int64     `json:"id"`
	WorkflowID   int64     `json:"workflow_id"`
	Head         string    `json:"head_sha"`
	Branch       string    `json:"head_branch"`
	Name         string    `json:"name"`
	Path         string    `json:"path"`
	DisplayTitle string    `json:"display_title"`
	Status       string    `json:"status"`
	Conclusion   string    `json:"conclusion"`
	Attempt      int       `json:"run_attempt"`
	Started      time.Time `json:"run_started_at"`
	Updated      time.Time `json:"updated_at"`
}

type workflowJob struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

func batchHead(b *core.Batch) string {
	if len(b.Members) == 0 {
		return b.Base
	}
	return b.Members[len(b.Members)-1].Commit
}

func workflowPath(workflow string) string {
	return "/actions/workflows/" + url.PathEscape(path.Base(workflow))
}

func (a *Actions) eachRun(ctx context.Context, endpoint string, visit func(workflowRun) bool) error {
	return a.api.Pages(ctx, endpoint, func(raw json.RawMessage) (bool, error) {
		var page struct {
			Runs []workflowRun `json:"workflow_runs"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return false, err
		}
		for _, run := range page.Runs {
			if !visit(run) {
				return false, nil
			}
		}
		return true, nil
	})
}

func (a *Actions) dispatch(ctx context.Context, workflow string, ref string, inputs map[string]string) error {
	request := struct {
		Ref    string            `json:"ref"`
		Inputs map[string]string `json:"inputs,omitempty"`
	}{Ref: ref, Inputs: inputs}
	_, err := a.api.Request(ctx, http.MethodPost, workflowPath(workflow)+"/dispatches", request, nil)
	return err
}

func (a *Actions) Redispatch(ctx context.Context) error {
	if a.cfg.TickWorkflow == "" || a.cfg.BaseBranch == "" {
		return fmt.Errorf("ci.tick and base_branch are required to redispatch")
	}
	return a.dispatch(ctx, a.cfg.TickWorkflow, a.cfg.BaseBranch, nil)
}

func (a *Actions) StartBatch(ctx context.Context, b *core.Batch) error {
	for _, workflow := range a.cfg.BatchWorkflows {
		found := false
		endpoint := workflowPath(workflow) + "/runs?event=workflow_dispatch&per_page=100&head_sha=" + url.QueryEscape(batchHead(b))
		err := a.eachRun(ctx, endpoint, func(run workflowRun) bool {
			found = run.Branch == b.Branch
			return !found
		})
		if err != nil {
			return err
		}
		if !found {
			if err := a.dispatch(ctx, workflow, b.Branch, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *Actions) isReplay(run workflowRun) bool {
	if a.cfg.ReplayWorkflow == "" {
		return false
	}
	if id, err := strconv.ParseInt(a.cfg.ReplayWorkflow, 10, 64); err == nil {
		return run.WorkflowID == id
	}
	filename, _, _ := strings.Cut(run.Path, "@")
	return path.Base(filename) == path.Base(a.cfg.ReplayWorkflow)
}

func (a *Actions) BatchRun(ctx context.Context, b *core.Batch) (*core.Run, error) {
	var runs []workflowRun
	err := a.eachRun(ctx, "/actions/runs?per_page=100&head_sha="+url.QueryEscape(batchHead(b)), func(run workflowRun) bool {
		if run.Branch == b.Branch && !a.isReplay(run) {
			runs = append(runs, run)
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	return a.combine(ctx, runs)
}

func (a *Actions) combine(ctx context.Context, runs []workflowRun) (*core.Run, error) {
	if len(runs) == 0 {
		return nil, nil
	}
	combined := &core.Run{State: core.RunDone, Passed: true}
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, strconv.FormatInt(run.ID, 10))
		if run.Status != "completed" {
			if run.Status == "in_progress" || combined.State == core.RunRunning {
				combined.State = core.RunRunning
			} else {
				combined.State = core.RunQueued
			}
			combined.RerunsPending = combined.RerunsPending || run.Attempt > 1
		} else {
			// A run whose jobs were all skipped (a workflow_run listener whose condition did
			// not match the batch) has nothing to fail.
			combined.Passed = combined.Passed && (run.Conclusion == "success" || run.Conclusion == "skipped")
			if run.Updated.After(combined.FinishedAt) {
				combined.FinishedAt = run.Updated
			}
			jobs, err := a.jobs(ctx, run.ID)
			if err != nil {
				return nil, err
			}
			for _, job := range jobs {
				combined.RerunsPending = combined.RerunsPending || job.Status == "queued"
			}
		}
		if !run.Started.IsZero() && (combined.StartedAt.IsZero() || run.Started.Before(combined.StartedAt)) {
			combined.StartedAt = run.Started
		}
	}
	slices.Sort(ids)
	combined.ID = strings.Join(ids, ",")
	if combined.State != core.RunDone {
		combined.Passed = false
		combined.FinishedAt = time.Time{}
	}
	return combined, nil
}

// Replay workflows set run-name to 'mq replay <batch_key> <run_ids>'. Actions
// exposes it as display_title on the workflow run.
func replayTitle(b *core.Batch, run *core.Run) string {
	return "mq replay " + b.Key + " " + run.ID
}

func (a *Actions) replay(ctx context.Context, b *core.Batch, run *core.Run) (workflowRun, error) {
	if a.cfg.ReplayWorkflow == "" {
		return workflowRun{}, fmt.Errorf("replay workflow is required")
	}
	var match workflowRun
	endpoint := workflowPath(a.cfg.ReplayWorkflow) + "/runs?event=workflow_dispatch&per_page=100&branch=" + url.QueryEscape(b.Branch)
	err := a.eachRun(ctx, endpoint, func(candidate workflowRun) bool {
		if candidate.DisplayTitle == replayTitle(b, run) && candidate.Head == batchHead(b) {
			match = candidate
			return false
		}
		return true
	})
	return match, err
}

func (a *Actions) StartReplay(ctx context.Context, b *core.Batch, run *core.Run) error {
	existing, err := a.replay(ctx, b, run)
	if err != nil || existing.ID != 0 {
		return err
	}
	return a.dispatch(ctx, a.cfg.ReplayWorkflow, b.Branch, map[string]string{"batch_key": b.Key, "run_ids": run.ID})
}

func (a *Actions) ReplayRun(ctx context.Context, b *core.Batch, run *core.Run) (*core.Run, error) {
	existing, err := a.replay(ctx, b, run)
	if err != nil || existing.ID == 0 {
		return nil, err
	}
	return a.combine(ctx, []workflowRun{existing})
}

func (a *Actions) jobs(ctx context.Context, id int64) ([]workflowJob, error) {
	var jobs []workflowJob
	endpoint := fmt.Sprintf("/actions/runs/%d/jobs?filter=latest&per_page=100", id)
	err := a.api.Pages(ctx, endpoint, func(raw json.RawMessage) (bool, error) {
		var page struct {
			Jobs []workflowJob `json:"jobs"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return false, err
		}
		jobs = append(jobs, page.Jobs...)
		return true, nil
	})
	return jobs, err
}

func (a *Actions) Jobs(ctx context.Context, run *core.Run) ([]ci.Job, error) {
	type namedJob struct {
		run workflowRun
		job workflowJob
	}
	var jobs []namedJob
	for _, encoded := range strings.Split(run.ID, ",") {
		id, err := strconv.ParseInt(encoded, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid Actions run id %q", encoded)
		}
		var metadata workflowRun
		if _, err := a.api.Request(ctx, http.MethodGet, fmt.Sprintf("/actions/runs/%d", id), nil, &metadata); err != nil {
			return nil, err
		}
		result, err := a.jobs(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, job := range result {
			if job.Conclusion == "skipped" {
				continue
			}
			jobs = append(jobs, namedJob{metadata, job})
		}
	}
	slices.SortStableFunc(jobs, func(a, b namedJob) int {
		if order := strings.Compare(a.run.Name, b.run.Name); order != 0 {
			return order
		}
		return strings.Compare(a.job.Name, b.job.Name)
	})
	result := make([]ci.Job, 0, len(jobs))
	for _, item := range jobs {
		result = append(result, ci.Job{
			ID: strconv.FormatInt(item.job.ID, 10), Workflow: item.run.Name,
			WorkflowRef: strings.SplitN(item.run.Path, "@", 2)[0],
			RunID:       strconv.FormatInt(item.run.ID, 10), Attempt: item.run.Attempt,
			Name: item.job.Name, Passed: item.job.Conclusion == "success",
		})
	}
	return result, nil
}

func (a *Actions) RecentBatchDurations(ctx context.Context, n int) ([]int64, error) {
	if n <= 0 {
		return nil, nil
	}
	var durations []int64
	err := a.eachRun(ctx, "/actions/runs?status=completed&per_page=100", func(run workflowRun) bool {
		if run.Attempt == 1 && strings.HasPrefix(run.Branch, "mq/batch-") && !a.isReplay(run) &&
			!run.Started.IsZero() && !run.Updated.Before(run.Started) {
			durations = append(durations, int64(run.Updated.Sub(run.Started)/time.Second))
		}
		return len(durations) < n
	})
	return durations, err
}
