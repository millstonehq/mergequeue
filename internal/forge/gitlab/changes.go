package gitlab

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/gitlabapi"
	"github.com/millstonehq/mergequeue/internal/machine"
)

type mergeRequest struct {
	IID                 int       `json:"iid"`
	SHA                 string    `json:"sha"`
	State               string    `json:"state"`
	TargetBranch        string    `json:"target_branch"`
	Draft               bool      `json:"draft"`
	HasConflicts        bool      `json:"has_conflicts"`
	DetailedMergeStatus string    `json:"detailed_merge_status"`
	HeadPipeline        *pipeline `json:"head_pipeline"`
	Author              struct {
		ID int `json:"id"`
	} `json:"author"`
}

type pipeline struct {
	ID  int    `json:"id"`
	SHA string `json:"sha"`
	Ref string `json:"ref"`
}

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

func (f *Forge) inspect(ctx context.Context, mr mergeRequest, pipelines map[string]pipeline) admission {
	a := admission{Change: machine.Change{ID: mr.IID, Head: mr.SHA}}
	at, err := f.labeledAt(ctx, mr.IID)
	if err == nil {
		a.LabeledAt = at
		err = f.admit(ctx, mr.IID, mr.SHA, pipelines)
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
	listed, err := gitlabapi.All[mergeRequest](ctx, f.api, "/merge_requests", url.Values{
		"state": {"opened"}, "target_branch": {f.cfg.BaseBranch}, "labels": {f.cfg.Label},
		// Asks GitLab to recompute stale conflict flags.
		"with_merge_status_recheck": {"true"},
	})
	if err != nil {
		return nil, err
	}
	var changes []forge.Change
	heads := map[int]string{}
	pipelines := map[string]pipeline{}
	for _, mr := range listed {
		a := f.inspect(ctx, mr, pipelines)
		changes = append(changes, forge.Change{Change: a.Change})
		heads[mr.IID] = mr.SHA
	}
	f.headsMu.Lock()
	f.heads, f.pipelines = heads, pipelines
	f.headsMu.Unlock()
	return changes, nil
}

// labeledAt is the time the queue label was last added.
func (f *Forge) labeledAt(ctx context.Context, iid int) (time.Time, error) {
	type event struct {
		Action    string    `json:"action"`
		CreatedAt time.Time `json:"created_at"`
		Label     struct {
			Name string `json:"name"`
		} `json:"label"`
	}
	events, err := gitlabapi.All[event](ctx, f.api, mrPath(iid)+"/resource_label_events", nil)
	if err != nil {
		return time.Time{}, err
	}
	var latest time.Time
	for _, e := range events {
		if e.Action == "add" && e.Label.Name == f.cfg.Label && e.CreatedAt.After(latest) {
			latest = e.CreatedAt
		}
	}
	if latest.IsZero() {
		return latest, fmt.Errorf("no event adds the label %q", f.cfg.Label)
	}
	return latest, nil
}

func mrPath(iid int) string { return "/merge_requests/" + strconv.Itoa(iid) }

func (f *Forge) mergeRequest(ctx context.Context, iid int) (mergeRequest, error) {
	var mr mergeRequest
	err := f.api.Get(ctx, mrPath(iid), nil, &mr)
	return mr, err
}

// admit returns why the merge request may not join a batch at head, or nil. The queue's push
// bypasses GitLab's merge checks, so they are all made here. It notes the head pipeline in
// pipelines, under the commit it ran on.
func (f *Forge) admit(ctx context.Context, iid int, head string, pipelines map[string]pipeline) error {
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

// Require GitLab approval and count only approvers other than the author.
func (f *Forge) approved(ctx context.Context, mr mergeRequest) error {
	var a struct {
		Approved      bool `json:"approved"`
		ApprovalsLeft int  `json:"approvals_left"` // null on CE
		ApprovedBy    []struct {
			User struct {
				ID int `json:"id"`
			} `json:"user"`
		} `json:"approved_by"`
	}
	if err := f.api.Get(ctx, mrPath(mr.IID)+"/approvals", nil, &a); err != nil {
		return err
	}
	others := 0
	for _, by := range a.ApprovedBy {
		// Without both ids the approver cannot be told apart from the author.
		if by.User.ID != 0 && mr.Author.ID != 0 && by.User.ID != mr.Author.ID {
			others++
		}
	}
	// "approved" is true with no approver when the project has no approval rule.
	if !a.Approved || a.ApprovalsLeft > 0 || others < f.cfg.MinApprovals {
		return refusal("approval is missing")
	}
	return nil
}

func (f *Forge) noRequestedChanges(ctx context.Context, iid int) error {
	type reviewer struct {
		State string `json:"state"`
	}
	reviewers, err := gitlabapi.All[reviewer](ctx, f.api, mrPath(iid)+"/reviewers", nil)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(reviewers, func(r reviewer) bool { return r.State == "requested_changes" }) {
		return refusal("a reviewer requested changes")
	}
	return nil
}

// resolved reads the threads themselves: blocking_discussions_resolved is true whenever the
// project does not require resolution.
func (f *Forge) resolved(ctx context.Context, iid int) error {
	type discussion struct {
		Notes []struct {
			Resolvable bool `json:"resolvable"`
			Resolved   bool `json:"resolved"`
		} `json:"notes"`
	}
	threads, err := gitlabapi.All[discussion](ctx, f.api, mrPath(iid)+"/discussions", nil)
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
	type block struct {
		Blocking struct {
			State string `json:"state"`
		} `json:"blocking_merge_request"`
	}
	blocks, err := gitlabapi.All[block](ctx, f.api, mrPath(iid)+"/blocks", nil)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(blocks, func(b block) bool { return b.Blocking.State != "merged" }) {
		return refusal("another merge request blocks it")
	}
	return nil
}

func (f *Forge) requiredJobs(ctx context.Context, mr mergeRequest) error {
	p := mr.HeadPipeline
	if p == nil || p.ID == 0 {
		return refusal("it has no head pipeline")
	}
	if p.SHA != mr.SHA {
		if err := f.mergedResultOf(ctx, mr, p.SHA, p.Ref); err != nil {
			return err
		}
	}
	type job struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	passed := map[string]bool{}
	// Trigger jobs are listed apart from the others.
	for _, kind := range []string{"/jobs", "/bridges"} {
		jobs, err := gitlabapi.All[job](ctx, f.api, "/pipelines/"+strconv.Itoa(p.ID)+kind, nil)
		if err != nil {
			return err
		}
		for _, j := range jobs {
			prior, seen := passed[j.Name]
			passed[j.Name] = j.Status == "success" && (!seen || prior)
		}
	}
	var missing []string
	for _, name := range f.cfg.RequiredJobs {
		jobs, complete, err := gitlabapi.RequiredJobs(name, passed)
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
func (f *Forge) mergedResultOf(ctx context.Context, mr mergeRequest, sha, ref string) error {
	stale := refusal("its head pipeline is for another commit")
	prefix := "refs/merge-requests/" + strconv.Itoa(mr.IID) + "/"
	if !isSHA(sha) || (ref != prefix+"merge" && ref != prefix+"train") {
		return stale
	}
	var commit struct {
		ParentIDs []string `json:"parent_ids"`
	}
	if err := f.api.Get(ctx, "/repository/commits/"+sha, nil, &commit); err != nil {
		return err
	}
	if !slices.Contains(commit.ParentIDs, mr.SHA) {
		return stale
	}
	return nil
}
