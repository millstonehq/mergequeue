package gitlab

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/gitlabclient"
	"github.com/millstonehq/mergequeue/internal/gitlabjob"
	"github.com/millstonehq/mergequeue/internal/machine"
	sdk "gitlab.com/gitlab-org/api/client-go"
)

// admittedStatus is each detailed_merge_status that lets a merge request in; any other,
// known or not, keeps it out. The CI values and need_rebase say nothing the queue does not
// check itself: required jobs are read by name, and the queue computes the merged tree.
var admittedStatus = map[string]bool{
	"mergeable": true, "ci_must_pass": true, "ci_still_running": true, "need_rebase": true,
}

// unsettled is each detailed_merge_status under which GitLab has not decided yet.
var unsettled = map[string]bool{"approvals_syncing": true, "checking": true, "preparing": true, "unchecked": true}

// refusal is a definite answer that a merge request may not merge as it is. Any other error
// from admit means its details could not be read.
type refusal string

func (r refusal) Error() string { return string(r) }

func (f *Forge) Readiness(ctx context.Context, head machine.Member) (forge.Checks, error) {
	pipelines := map[string]sdk.Pipeline{}
	checks, err := f.admit(ctx, head.ID, head.Head, pipelines)
	f.headsMu.Lock()
	for sha, p := range pipelines {
		f.pipelines[sha] = p
	}
	f.headsMu.Unlock()
	var refused refusal
	if errors.As(err, &refused) {
		return forge.Checks{Result: machine.Readiness{State: machine.Pending, Reason: string(refused)}}, nil
	}
	if err != nil {
		return forge.Checks{}, err
	}
	return checks, nil
}

func (f *Forge) Changes(ctx context.Context) ([]forge.Change, error) {
	listed, err := gitlabclient.Pages("/merge_requests", func(page sdk.PaginationOptionFunc) ([]*sdk.BasicMergeRequest, *sdk.Response, error) {
		return f.api.MergeRequests.ListProjectMergeRequests(f.cfg.Project, &sdk.ListProjectMergeRequestsOptions{
			ListOptions: gitlabclient.FirstPage(), State: sdk.Ptr("opened"), TargetBranch: &f.cfg.BaseBranch,
			Labels: &sdk.LabelOptions{f.cfg.Label}, WithMergeStatusRecheck: sdk.Ptr(true),
		}, sdk.WithContext(ctx), page)
	})
	if err != nil {
		return nil, err
	}
	var changes []forge.Change
	heads := map[int]string{}
	pipelines := map[string]sdk.Pipeline{}
	for _, mr := range listed {
		at, err := f.labeledAt(ctx, int(mr.IID))
		if err != nil {
			log.Printf("mq: could not read label time for !%d: %v", mr.IID, err)
		}
		changes = append(changes, forge.Change{Change: machine.Change{ID: int(mr.IID), Head: mr.SHA, LabeledAt: at}})
		heads[int(mr.IID)] = mr.SHA
	}
	f.headsMu.Lock()
	f.heads, f.pipelines = heads, pipelines
	f.headsMu.Unlock()
	return changes, nil
}

// labeledAt is the time the queue label was last added.
func (f *Forge) labeledAt(ctx context.Context, iid int) (time.Time, error) {
	events, err := gitlabclient.Pages(mrPath(iid)+"/resource_label_events", func(page sdk.PaginationOptionFunc) ([]*sdk.LabelEvent, *sdk.Response, error) {
		return f.api.ResourceLabelEvents.ListMergeRequestsLabelEvents(f.cfg.Project, int64(iid), &sdk.ListLabelEventsOptions{ListOptions: gitlabclient.FirstPage()}, sdk.WithContext(ctx), page)
	})
	if err != nil {
		return time.Time{}, err
	}
	var latest time.Time
	for _, e := range events {
		if e != nil && e.Action == "add" && e.CreatedAt != nil && e.Label.Name == f.cfg.Label && e.CreatedAt.After(latest) {
			latest = *e.CreatedAt
		}
	}
	if latest.IsZero() {
		return latest, fmt.Errorf("no event adds the label %q", f.cfg.Label)
	}
	return latest, nil
}

func mrPath(iid int) string { return "/merge_requests/" + strconv.Itoa(iid) }

func (f *Forge) mergeRequest(ctx context.Context, iid int) (*sdk.MergeRequest, error) {
	mr, _, err := f.api.MergeRequests.GetMergeRequest(f.cfg.Project, int64(iid), nil, sdk.WithContext(ctx))
	return mr, err
}

// admit returns why the merge request may not join a batch at head as a refusal, or the
// state of its required jobs. The queue's push bypasses GitLab's merge checks, so they are all
// made here. It notes the head pipeline in pipelines, under the commit it ran on.
func (f *Forge) admit(ctx context.Context, iid int, head string, pipelines map[string]sdk.Pipeline) (forge.Checks, error) {
	mr, err := f.mergeRequest(ctx, iid)
	if err != nil {
		return forge.Checks{}, err
	}
	if p := mr.HeadPipeline; p != nil && p.ID != 0 {
		pipelines[p.SHA] = *p
	}
	switch {
	case !isSHA(head) || mr.SHA != head:
		return forge.Checks{}, errors.New("its head is moving")
	case mr.State != "opened":
		return forge.Checks{}, refusal("it is not open")
	case mr.TargetBranch != f.cfg.BaseBranch:
		return forge.Checks{}, refusal("it targets another branch")
	case mr.Draft:
		return forge.Checks{}, refusal("it is a draft")
	case mr.HasConflicts:
		return forge.Checks{}, refusal("it has conflicts")
	case !admittedStatus[mr.DetailedMergeStatus] && !unsettled[mr.DetailedMergeStatus]:
		return forge.Checks{}, refusal(fmt.Sprintf("GitLab reports %q", mr.DetailedMergeStatus))
	}
	if err := f.approved(ctx, mr); err != nil {
		return forge.Checks{}, err
	}
	checks := []func(context.Context, int) error{f.noRequestedChanges, f.resolved}
	if f.cfg.CheckBlockingMRs {
		checks = append(checks, f.unblocked)
	}
	for _, check := range checks {
		if err := check(ctx, iid); err != nil {
			return forge.Checks{}, err
		}
	}
	jobs, err := f.requiredJobs(ctx, mr)
	if err != nil {
		return forge.Checks{}, err
	}
	if jobs.Result.State != machine.Ready {
		return jobs, nil
	}
	// Last, so that a definite refusal above is reported as one.
	if unsettled[mr.DetailedMergeStatus] {
		return forge.Checks{}, fmt.Errorf("GitLab reports %q", mr.DetailedMergeStatus)
	}
	return jobs, nil
}

// Require GitLab approval and MinApprovals approvers other than the author.
func (f *Forge) approved(ctx context.Context, mr *sdk.MergeRequest) error {
	a, _, err := f.api.MergeRequestApprovals.GetConfiguration(f.cfg.Project, mr.IID, sdk.WithContext(ctx))
	if err != nil {
		return err
	}
	others := 0
	for _, by := range a.ApprovedBy {
		// Without both ids the approver cannot be told apart from the author.
		if by != nil && by.User != nil && mr.Author != nil && by.User.ID != 0 && mr.Author.ID != 0 && by.User.ID != mr.Author.ID {
			others++
		}
	}
	// GitLab Free reports "approved" false until someone approves, even with no approval
	// rule, so min_approvals 0 there still needs one approval: the author's own counts.
	if !a.Approved || a.ApprovalsLeft > 0 || others < *f.cfg.MinApprovals {
		return refusal("approval is missing")
	}
	return nil
}

func (f *Forge) noRequestedChanges(ctx context.Context, iid int) error {
	reviewers, err := gitlabclient.Pages(mrPath(iid)+"/reviewers", func(page sdk.PaginationOptionFunc) ([]*sdk.MergeRequestReviewer, *sdk.Response, error) {
		return f.api.MergeRequests.GetMergeRequestReviewers(f.cfg.Project, int64(iid), sdk.WithContext(ctx), gitlabclient.PageSize, page)
	})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(reviewers, func(r *sdk.MergeRequestReviewer) bool { return r == nil || r.State == "requested_changes" }) {
		return refusal("a reviewer requested changes")
	}
	return nil
}

// resolved reads the threads themselves: blocking_discussions_resolved is true whenever the
// project does not require resolution.
func (f *Forge) resolved(ctx context.Context, iid int) error {
	threads, err := gitlabclient.RedactedPages(mrPath(iid)+"/discussions", func(page sdk.PaginationOptionFunc) ([]*sdk.Discussion, *sdk.Response, error) {
		return f.api.Discussions.ListMergeRequestDiscussions(f.cfg.Project, int64(iid), &sdk.ListMergeRequestDiscussionsOptions{ListOptions: gitlabclient.FirstPage()}, sdk.WithContext(ctx), page)
	})
	if err != nil {
		return err
	}
	for _, t := range threads {
		for _, n := range t.Notes {
			if n.Resolvable && !n.Resolved {
				return refusal("a thread is unresolved")
			}
		}
	}
	return nil
}

// unblocked requires every blocking merge request to be merged. A closed one still blocks,
// as in GitLab.
func (f *Forge) unblocked(ctx context.Context, iid int) error {
	blocks, err := gitlabclient.Pages(mrPath(iid)+"/blocks", func(page sdk.PaginationOptionFunc) ([]sdk.MergeRequestDependency, *sdk.Response, error) {
		return f.api.MergeRequests.GetMergeRequestDependencies(f.cfg.Project, int64(iid), sdk.WithContext(ctx), gitlabclient.PageSize, page)
	})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(blocks, func(b sdk.MergeRequestDependency) bool { return b.BlockingMergeRequest.State != "merged" }) {
		return refusal("another merge request blocks it")
	}
	return nil
}

// jobRun is one job of a pipeline, as the queue reads it.
type jobRun struct {
	status   string
	finished *time.Time
}

// requiredJobs reads each required name on the head pipeline. A failed job is Red; a job still
// to run is Pending; a name with no job, or with a job that ended canceled or skipped, is
// missing and expires through ready_within. Every job of the name passing is Ready.
func (f *Forge) requiredJobs(ctx context.Context, mr *sdk.MergeRequest) (forge.Checks, error) {
	ready := forge.Checks{Result: machine.Readiness{State: machine.Ready}}
	p := mr.HeadPipeline
	if p == nil || p.ID == 0 {
		return f.allMissing(), nil
	}
	if p.SHA != mr.SHA {
		err := f.mergedResultOf(ctx, mr, p.SHA, p.Ref)
		var refused refusal
		if errors.As(err, &refused) {
			return f.allMissing(), nil
		}
		if err != nil {
			return forge.Checks{}, err
		}
	}
	runs := map[string][]jobRun{}
	path := fmt.Sprintf("/pipelines/%d", p.ID)
	jobs, err := gitlabclient.Pages(path+"/jobs", func(page sdk.PaginationOptionFunc) ([]*sdk.Job, *sdk.Response, error) {
		return f.api.Jobs.ListPipelineJobs(f.cfg.Project, p.ID, &sdk.ListJobsOptions{ListOptions: gitlabclient.FirstPage()}, sdk.WithContext(ctx), page)
	})
	if err != nil {
		return forge.Checks{}, err
	}
	for _, j := range jobs {
		runs[j.Name] = append(runs[j.Name], jobRun{j.Status, j.FinishedAt})
	}
	// Trigger jobs are listed apart from the others.
	bridges, err := gitlabclient.Pages(path+"/bridges", func(page sdk.PaginationOptionFunc) ([]*sdk.Bridge, *sdk.Response, error) {
		return f.api.Jobs.ListPipelineBridges(f.cfg.Project, p.ID, &sdk.ListJobsOptions{ListOptions: gitlabclient.FirstPage()}, sdk.WithContext(ctx), page)
	})
	if err != nil {
		return forge.Checks{}, err
	}
	for _, j := range bridges {
		runs[j.Name] = append(runs[j.Name], jobRun{j.Status, j.FinishedAt})
	}

	var pipelineChange time.Time
	for _, at := range []*time.Time{p.UpdatedAt, p.CreatedAt} {
		if at != nil && !at.IsZero() {
			pipelineChange = *at
			break
		}
	}
	checks := ready
	for _, name := range f.cfg.RequiredJobs {
		names, complete, err := gitlabjob.RequiredJobs(name, runs)
		if err != nil {
			return forge.Checks{}, err
		}
		failed, waiting, ended := false, false, !complete
		var last time.Time
		for _, job := range names {
			for _, run := range runs[job] {
				switch {
				case run.status == "success":
				case run.status == "failed":
					failed = true
				case run.status == "canceled" || run.status == "skipped":
					ended = true
				default:
					// created, waiting_for_resource, preparing, pending, running, manual and
					// scheduled are still to run, and so is any status GitLab adds later.
					waiting = true
				}
				if run.finished != nil && run.finished.After(last) {
					last = *run.finished
				}
			}
		}
		switch {
		case failed:
			return forge.Checks{Result: machine.Readiness{State: machine.Red, Reason: fmt.Sprintf("required check %s concluded failed", name)}}, nil
		case waiting:
			checks.Result = machine.Readiness{State: machine.Pending, Reason: "required job " + name + " has not finished"}
		case ended:
			if last.IsZero() {
				last = pipelineChange
			}
			checks.Missing = append(checks.Missing, forge.MissingCheck{Name: name, LastChange: last})
		}
	}
	if len(checks.Missing) > 0 && checks.Result.State == machine.Ready {
		checks.Result = machine.Readiness{State: machine.Pending, Reason: "required job " + checks.Missing[0].Name + " has not run"}
	}
	return checks, nil
}

// allMissing reports every required job missing, with no change of its own.
func (f *Forge) allMissing() forge.Checks {
	checks := forge.Checks{Result: machine.Readiness{State: machine.Pending, Reason: "its head pipeline has not run on the head"}}
	for _, name := range f.cfg.RequiredJobs {
		checks.Missing = append(checks.Missing, forge.MissingCheck{Name: name})
	}
	return checks
}

// mergedResultOf accepts a merged-results pipeline, which runs on a merge of the head and the
// target rather than on the head.
func (f *Forge) mergedResultOf(ctx context.Context, mr *sdk.MergeRequest, sha, ref string) error {
	stale := refusal("its head pipeline is for another commit")
	prefix := "refs/merge-requests/" + strconv.FormatInt(mr.IID, 10) + "/"
	if !isSHA(sha) || (ref != prefix+"merge" && ref != prefix+"train") {
		return stale
	}
	commit, _, err := f.api.Commits.GetCommit(f.cfg.Project, sha, nil, sdk.WithContext(ctx))
	if err != nil {
		return err
	}
	if !slices.Contains(commit.ParentIDs, mr.SHA) {
		return stale
	}
	return nil
}
