package gitlab

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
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

// The queue needs only Ready. For diagnostics, distinguish a definite
// refusal from an unavailable observation that the next tick can read.
type admission struct {
	machine.Change
	Unread bool
}

func (f *Forge) inspect(ctx context.Context, mr *sdk.BasicMergeRequest, pipelines map[string]sdk.Pipeline) admission {
	a := admission{Change: machine.Change{ID: int(mr.IID), Head: mr.SHA}}
	at, err := f.labeledAt(ctx, int(mr.IID))
	if err == nil {
		a.LabeledAt = at
		err = f.admit(ctx, int(mr.IID), mr.SHA, pipelines)
	}
	a.Ready = err == nil
	if err != nil {
		var refused refusal
		a.Unread = !errors.As(err, &refused)
		if a.Unread {
			log.Printf("mq: could not read !%d: %v", mr.IID, err)
		} else {
			log.Printf("mq: !%d is not ready: %v", mr.IID, err)
		}
	}
	return a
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
		a := f.inspect(ctx, mr, pipelines)
		changes = append(changes, forge.Change{Change: a.Change})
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

// admit returns why the merge request may not join a batch at head, or nil. The queue's push
// bypasses GitLab's merge checks, so they are all made here. It notes the head pipeline in
// pipelines, under the commit it ran on.
func (f *Forge) admit(ctx context.Context, iid int, head string, pipelines map[string]sdk.Pipeline) error {
	mr, err := f.mergeRequest(ctx, iid)
	if err != nil {
		return err
	}
	if p := mr.HeadPipeline; p != nil && p.ID != 0 {
		pipelines[p.SHA] = *p
	}
	switch {
	case !isSHA(head) || mr.SHA != head:
		return errors.New("its head is moving")
	case mr.State != "opened":
		return refusal("it is not open")
	case mr.TargetBranch != f.cfg.BaseBranch:
		return refusal("it targets another branch")
	case mr.Draft:
		return refusal("it is a draft")
	case mr.HasConflicts:
		return refusal("it has conflicts")
	case !admittedStatus[mr.DetailedMergeStatus] && !unsettled[mr.DetailedMergeStatus]:
		return refusal(fmt.Sprintf("GitLab reports %q", mr.DetailedMergeStatus))
	}
	if err := f.approved(ctx, mr); err != nil {
		return err
	}
	checks := []func(context.Context, int) error{f.noRequestedChanges, f.resolved}
	if f.cfg.CheckBlockingMRs {
		checks = append(checks, f.unblocked)
	}
	for _, check := range checks {
		if err := check(ctx, iid); err != nil {
			return err
		}
	}
	if err := f.requiredJobs(ctx, mr); err != nil {
		return err
	}
	// Last, so that a definite refusal above is reported as one.
	if unsettled[mr.DetailedMergeStatus] {
		return fmt.Errorf("GitLab reports %q", mr.DetailedMergeStatus)
	}
	return nil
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
	// "approved" is true with no approver when the project has no approval rule.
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
	threads, err := gitlabclient.Pages(mrPath(iid)+"/discussions", func(page sdk.PaginationOptionFunc) ([]*sdk.Discussion, *sdk.Response, error) {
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

func (f *Forge) requiredJobs(ctx context.Context, mr *sdk.MergeRequest) error {
	p := mr.HeadPipeline
	if p == nil || p.ID == 0 {
		return refusal("it has no head pipeline")
	}
	if p.SHA != mr.SHA {
		if err := f.mergedResultOf(ctx, mr, p.SHA, p.Ref); err != nil {
			return err
		}
	}
	passed := map[string]bool{}
	record := func(name, status string) {
		prior, seen := passed[name]
		passed[name] = status == "success" && (!seen || prior)
	}
	path := fmt.Sprintf("/pipelines/%d", p.ID)
	jobs, err := gitlabclient.Pages(path+"/jobs", func(page sdk.PaginationOptionFunc) ([]*sdk.Job, *sdk.Response, error) {
		return f.api.Jobs.ListPipelineJobs(f.cfg.Project, p.ID, &sdk.ListJobsOptions{ListOptions: gitlabclient.FirstPage()}, sdk.WithContext(ctx), page)
	})
	if err != nil {
		return err
	}
	for _, j := range jobs {
		record(j.Name, j.Status)
	}
	// Trigger jobs are listed apart from the others.
	bridges, err := gitlabclient.Pages(path+"/bridges", func(page sdk.PaginationOptionFunc) ([]*sdk.Bridge, *sdk.Response, error) {
		return f.api.Jobs.ListPipelineBridges(f.cfg.Project, p.ID, &sdk.ListJobsOptions{ListOptions: gitlabclient.FirstPage()}, sdk.WithContext(ctx), page)
	})
	if err != nil {
		return err
	}
	for _, j := range bridges {
		record(j.Name, j.Status)
	}

	var missing []string
	for _, name := range f.cfg.RequiredJobs {
		jobs, complete, err := gitlabjob.RequiredJobs(name, passed)
		if err != nil {
			return err
		}
		if !complete || slices.ContainsFunc(jobs, func(job string) bool { return !passed[job] }) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return refusal("required jobs have not passed: " + strings.Join(missing, ", "))
	}
	return nil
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
