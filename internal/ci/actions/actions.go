// Package actions implements ci.CI for GitHub Actions.
//
// Required workflows are matched by their name (the workflow's `name:` key, which the API
// reports as a run's `name`). The replay run for a batch head is the replay workflow's newest
// workflow_dispatch run on the base branch whose title is ReplayRunName(head), so the replay
// workflow must declare `run-name: mq replay ${{ inputs.head }}`.
package actions

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/machine"
)

type Config struct {
	Repository     string   // owner/name
	BaseBranch     string   // the branch the replay and tick workflows are dispatched on
	Required       []string // workflow names that must pass on a batch head
	ReplayWorkflow string   // workflow file, e.g. .github/workflows/mq-replay.yml
	TickWorkflow   string   // workflow file, e.g. .github/workflows/mq-tick.yml
	BaseURL        string   // API root; https://api.github.com when empty
	Token          string   // needs actions: write; the workflow's own token can dispatch runs
	HTTPClient     *http.Client
}

type Actions struct {
	api *client
	cfg Config
}

var _ ci.CI = (*Actions)(nil)

func New(cfg Config) (*Actions, error) {
	switch {
	case cfg.BaseBranch == "":
		return nil, errors.New("base branch is required")
	case len(cfg.Required) == 0:
		return nil, errors.New("at least one required workflow is required")
	case cfg.ReplayWorkflow == "" || cfg.TickWorkflow == "":
		return nil, errors.New("replay and tick workflow files are required")
	}
	for i, name := range cfg.Required {
		if name == "" || slices.Contains(cfg.Required[:i], name) {
			return nil, fmt.Errorf("required workflow names must be non-empty and distinct: %q", name)
		}
	}
	api, err := newClient(cfg.BaseURL, cfg.Repository, cfg.Token, cfg.HTTPClient)
	if err != nil {
		return nil, err
	}
	return &Actions{api: api, cfg: cfg}, nil
}

// ReplayRunName is the run-name the replay workflow must give its run for head.
func ReplayRunName(head string) string { return "mq replay " + head }

// batchBranchPrefix is the prefix of machine.BatchBranch.
const batchBranchPrefix = "mq/batch-"

type workflowRun struct {
	ID           int64     `json:"id"`
	Name         string    `json:"name"`
	DisplayTitle string    `json:"display_title"`
	Event        string    `json:"event"`
	HeadBranch   string    `json:"head_branch"`
	HeadSHA      string    `json:"head_sha"`
	Status       string    `json:"status"`
	Conclusion   string    `json:"conclusion"`
	Attempt      int       `json:"run_attempt"`
	HTMLURL      string    `json:"html_url"`
	CreatedAt    time.Time `json:"created_at"`
}

type workflowJob struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Attempt    int    `json:"run_attempt"`
}

func (r workflowRun) done() bool { return r.Status == "completed" }

func (r workflowRun) state() machine.RunState {
	switch {
	case !r.done():
		return machine.RunRunning
	case r.Conclusion == "success":
		return machine.RunPassed
	}
	return machine.RunFailed
}

// newer orders runs newest first: by creation time, then by id.
func newer(a, b workflowRun) int {
	return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID))
}

func workflowEndpoint(file string) string {
	return "/actions/workflows/" + url.PathEscape(path.Base(file))
}

func (a *Actions) listRuns(ctx context.Context, endpoint string, visit func(workflowRun) bool) error {
	return a.api.pages(ctx, endpoint, func(raw json.RawMessage) (bool, error) {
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
		return len(page.Runs) > 0, nil
	})
}

// runsFor returns every run whose head commit is head, of any workflow and event.
func (a *Actions) runsFor(ctx context.Context, head string) ([]workflowRun, error) {
	if head == "" {
		return nil, errors.New("head is required")
	}
	query := url.Values{"head_sha": {head}, "per_page": {"100"}, "exclude_pull_requests": {"true"}}
	var runs []workflowRun
	err := a.listRuns(ctx, "/actions/runs?"+query.Encode(), func(run workflowRun) bool {
		if run.HeadSHA == head {
			runs = append(runs, run)
		}
		return true
	})
	return runs, err
}

// newestRequired maps each required workflow name to its newest run among runs.
func (a *Actions) newestRequired(runs []workflowRun) map[string]workflowRun {
	newest := map[string]workflowRun{}
	for _, run := range runs {
		if !slices.Contains(a.cfg.Required, run.Name) {
			continue
		}
		if old, ok := newest[run.Name]; !ok || newer(run, old) < 0 {
			newest[run.Name] = run
		}
	}
	return newest
}

func (a *Actions) Runs(ctx context.Context, head string) (ci.Runs, error) {
	runs, err := a.runsFor(ctx, head)
	if err != nil {
		return ci.Runs{}, err
	}
	newest := a.newestRequired(runs)
	if len(newest) == 0 {
		return ci.Runs{State: machine.RunNone}, nil
	}
	result := ci.Runs{State: machine.RunPassed}
	var firstFailed string
	for _, name := range a.cfg.Required {
		run, ok := newest[name]
		if !ok {
			result.State = machine.RunRunning
			continue
		}
		if result.URL == "" {
			result.URL = run.HTMLURL
		}
		switch run.state() {
		case machine.RunRunning:
			result.State = machine.RunRunning
		case machine.RunFailed:
			if result.State == machine.RunPassed {
				result.State = machine.RunFailed
			}
			if firstFailed == "" {
				firstFailed = run.HTMLURL
			}
		}
	}
	if firstFailed != "" {
		result.URL = firstFailed
	}
	if result.State != machine.RunFailed {
		return result, nil
	}
	for _, name := range a.cfg.Required {
		run := newest[name]
		if run.state() != machine.RunFailed {
			continue
		}
		jobs, err := a.failedJobs(ctx, run)
		if err != nil {
			return ci.Runs{}, err
		}
		result.Failed = append(result.Failed, jobs...)
	}
	return result, nil
}

// failedJobs lists the jobs of run's final attempt that finished without succeeding. Each
// job carries the attempt it last ran in, which is where its report was written.
func (a *Actions) failedJobs(ctx context.Context, run workflowRun) ([]ci.Job, error) {
	var failed []ci.Job
	// GitHub stops building a page of a large run's jobs after about 10 s and answers 502.
	// 100 jobs took longer than that, 50 took 7 s and 30 took 5 s.
	endpoint := fmt.Sprintf("/actions/runs/%d/jobs?filter=latest&per_page=30", run.ID)
	err := a.api.pages(ctx, endpoint, func(raw json.RawMessage) (bool, error) {
		var page struct {
			Jobs []workflowJob `json:"jobs"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return false, err
		}
		for _, job := range page.Jobs {
			if job.Status != "completed" || job.Conclusion == "success" || job.Conclusion == "skipped" || job.Conclusion == "neutral" {
				continue
			}
			failed = append(failed, ci.Job{
				Workflow: run.Name, RunID: strconv.FormatInt(run.ID, 10),
				Attempt: cmp.Or(job.Attempt, run.Attempt, 1), Name: job.Name,
			})
		}
		return len(page.Jobs) > 0, nil
	})
	slices.SortStableFunc(failed, func(x, y ci.Job) int { return strings.Compare(x.Name, y.Name) })
	return failed, err
}

type dispatchResponse struct {
	RunID int64 `json:"workflow_run_id"`
}

// dispatch sends workflow_dispatch for ref. With details, GitHub returns the run id; it is 0
// when the server answered 204 without one.
func (a *Actions) dispatch(ctx context.Context, workflow, ref string, inputs map[string]string, details bool) (int64, error) {
	request := struct {
		Ref              string            `json:"ref"`
		Inputs           map[string]string `json:"inputs,omitempty"`
		ReturnRunDetails bool              `json:"return_run_details,omitempty"`
	}{Ref: ref, Inputs: inputs, ReturnRunDetails: details}
	var response dispatchResponse
	_, err := a.api.do(ctx, http.MethodPost, workflow+"/dispatches", request, &response)
	return response.RunID, err
}

func (a *Actions) StartReplay(ctx context.Context, key, head string, commits []string, failed []ci.Job) error {
	if key == "" || head == "" || len(commits) == 0 {
		return errors.New("a replay needs the batch key, its head and its commits")
	}
	existing, err := a.findReplay(ctx, head)
	if err != nil || existing != nil {
		return err
	}
	if failed == nil {
		failed = []ci.Job{}
	}
	jobs, err := json.Marshal(failed)
	if err != nil {
		return err
	}
	inputs := map[string]string{"key": key, "head": head, "commits": strings.Join(commits, ","), "jobs": string(jobs)}
	id, err := a.dispatch(ctx, workflowEndpoint(a.cfg.ReplayWorkflow), a.cfg.BaseBranch, inputs, true)
	if err != nil || id == 0 {
		return err
	}
	// GitHub can show the workflow name before evaluating run-name. The
	// next tick needs the evaluated title, so re-read only this dispatch.
	want := ReplayRunName(head)
	for delay := 250 * time.Millisecond; ; delay *= 2 {
		var run workflowRun
		if _, err := a.api.do(ctx, http.MethodGet, fmt.Sprintf("/actions/runs/%d", id), nil, &run); err != nil {
			return err
		}
		if run.DisplayTitle == want {
			return nil
		}
		if run.done() || delay > 2*time.Second {
			return fmt.Errorf("replay run %d is titled %q, not %q: %s must set run-name: mq replay ${{ inputs.head }}",
				id, run.DisplayTitle, want, a.cfg.ReplayWorkflow)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// findReplay returns the replay run for head, or nil. GitHub lists runs newest first, so
// the first match is the newest.
func (a *Actions) findReplay(ctx context.Context, head string) (*workflowRun, error) {
	if head == "" {
		return nil, errors.New("head is required")
	}
	query := url.Values{"event": {"workflow_dispatch"}, "branch": {a.cfg.BaseBranch}, "per_page": {"100"}, "exclude_pull_requests": {"true"}}
	title := ReplayRunName(head)
	var found *workflowRun
	err := a.listRuns(ctx, workflowEndpoint(a.cfg.ReplayWorkflow)+"/runs?"+query.Encode(), func(run workflowRun) bool {
		if run.DisplayTitle == title {
			found = &run
			return false
		}
		return true
	})
	return found, err
}

// Replay reads the run named for this replay identifier.
func (a *Actions) Replay(ctx context.Context, key, head string) (ci.Replay, error) {
	run, err := a.findReplay(ctx, head)
	if err != nil {
		return ci.Replay{}, err
	}
	if run == nil {
		return ci.Replay{State: machine.RunNone}, nil
	}
	return ci.Replay{State: run.state(), URL: run.HTMLURL}, nil
}

// Cancel cancels the unfinished runs for head on batch branches, and its replay. Runs for
// head on any other branch (main, after a fast-forward) are left alone.
func (a *Actions) Cancel(ctx context.Context, head string) error {
	var cancel []workflowRun
	// Suffixed identifiers name replay attempts only.
	if !strings.Contains(head, "-") {
		runs, err := a.runsFor(ctx, head)
		if err != nil {
			return err
		}
		for _, run := range runs {
			if !run.done() && strings.HasPrefix(run.HeadBranch, batchBranchPrefix) {
				cancel = append(cancel, run)
			}
		}
	}
	replay, err := a.findReplay(ctx, head)
	if err != nil {
		return err
	}
	if replay != nil && !replay.done() {
		cancel = append(cancel, *replay)
	}
	var errs []error
	for _, run := range cancel {
		status, err := a.api.do(ctx, http.MethodPost, fmt.Sprintf("/actions/runs/%d/cancel", run.ID), nil, nil)
		if err != nil && status != http.StatusConflict { // 409: already finished
			errs = append(errs, fmt.Errorf("cancelling run %d: %w", run.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (a *Actions) Redispatch(ctx context.Context) error {
	_, err := a.dispatch(ctx, workflowEndpoint(a.cfg.TickWorkflow), a.cfg.BaseBranch, nil, false)
	return err
}
