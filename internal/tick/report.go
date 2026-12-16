package tick

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

const issueTitle = "Merge queue"

// reportStopped tells people the queue cannot read its own record and has stopped.
func reportStopped(ctx context.Context, q Queue, reason string, note func(string, error)) {
	note("report", q.Forge.UpsertIssue(ctx, issueTitle, "The queue has stopped: "+reason+".\n\nUpgrade the mq version the tick workflow runs.", true))
}

// report tells people what the tick did. It returns nothing: a failure here is logged through
// note and never reaches the queue's progress (DESIGN.md guarantee 4).
func report(ctx context.Context, q Queue, changes []forge.Change, prev, next machine.Record, merged []machine.Member, runs *ci.Runs, reason string, note func(string, error)) {
	changed := !equal(prev, next)
	for _, m := range merged {
		note("status", q.Forge.SetStatus(ctx, m.Head, forge.Status{State: forge.StatusSuccess, Description: "Merged by the merge queue"}))
	}
	for _, c := range changes {
		ex, out := next.Excluded[c.ID]
		if !out || ex.Head != c.Head {
			continue
		}
		marker := fmt.Sprintf("<!-- mq %s %d -->", ex.Head, ex.At.Unix())
		if ex.Reason == "merged" {
			if _, before := prev.Excluded[c.ID]; !changed || before || q.Config.LandViaAPI {
				continue
			}
			published := prev.Head
			if prev.Candidate != nil {
				published = prev.Candidate.Head
			}
			body := fmt.Sprintf("%s\nMerged by the merge queue in %s.", marker, published)
			note("comment", q.Forge.Comment(ctx, c.ID, marker, body))
			if q.Method == forge.Squash {
				note("close", q.Forge.Close(ctx, c.ID))
			}
			continue
		}
		// changes holds only labelled PRs, so a removal is reported on every tick until its
		// label is gone, including one recorded on a tick whose reads or reports failed. With
		// the label time unknown, prune cannot see a relabel, and the label may be the author's.
		if c.LabeledAt.IsZero() {
			continue
		}
		body := fmt.Sprintf("%s\nRemoved from the merge queue: %s.\n\nPush a fix or add the label again to retry.", marker, ex.Reason)
		note("comment", q.Forge.Comment(ctx, c.ID, marker, body))
		note("remove label", q.Forge.RemoveLabel(ctx, c.ID))
	}

	position := 0
	for _, c := range changes {
		status := forge.Status{State: forge.StatusPending}
		inBatch := slices.ContainsFunc(next.Members, func(m machine.Member) bool { return m.ID == c.ID && (!q.Config.KeepTested || m.Head == c.Head) })
		switch ex, out := next.Excluded[c.ID]; {
		case out && ex.Head == c.Head && ex.Reason == "merged":
			continue
		case out && ex.Head == c.Head:
			status = forge.Status{State: forge.StatusFailure, Description: "Removed: " + ex.Reason}
		case inBatch:
			status.Description = fmt.Sprintf("In the batch (%s)", next.Phase)
			if runs != nil {
				status.URL = runs.URL
			}
		case !c.Ready:
			status = requiredChecksStatus(c)
		default:
			position++
			status.Description = fmt.Sprintf("Queued, position %d", position)
		}
		description := []rune(status.Description)
		if len(description) > 140 {
			status.Description = string(description[:137]) + "..."
		}
		if !changed {
			ex, out := next.Excluded[c.ID]
			excluded := out && ex.Head == c.Head
			if c.Ready || excluded || inBatch ||
				(c.FailedCheck == "" && c.QueueStatus.State != forge.StatusFailure) || status == c.QueueStatus {
				continue
			}
		}
		note("status", q.Forge.SetStatus(ctx, c.Head, status))
	}

	if !changed {
		return
	}
	if prev.Phase != machine.Idle && next.Phase == machine.Idle {
		note("delete batch branches", q.Forge.DeleteBranches(ctx, ""))
		if prev.Head != "" && reason != "merged" {
			note("cancel runs", q.CI.Cancel(ctx, prev.Head))
			if prev.ReplayID() != prev.Head {
				note("cancel replay", q.CI.Cancel(ctx, prev.ReplayID()))
			}
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "State: **%s**. Last change: %s.\n", next.Phase, reason)
	if len(next.Members) > 0 {
		var ids []string
		for _, m := range next.Members {
			ids = append(ids, fmt.Sprintf("#%d", m.ID))
		}
		fmt.Fprintf(&b, "\nBatch: %s on %s.\n", strings.Join(ids, ", "), next.Base)
	}
	var out []string
	for _, c := range changes {
		if ex, ok := next.Excluded[c.ID]; ok && ex.Head == c.Head && ex.Reason != "merged" {
			out = append(out, fmt.Sprintf("- #%d: %s", c.ID, ex.Reason))
		}
	}
	slices.Sort(out)
	if len(out) > 0 {
		fmt.Fprintf(&b, "\nRemoved from the queue:\n%s\n", strings.Join(out, "\n"))
	}
	note("issue", q.Forge.UpsertIssue(ctx, issueTitle, b.String(), true))
}

func requiredChecksStatus(c forge.Change) forge.Status {
	if c.FailedCheck != "" {
		return forge.Status{State: forge.StatusFailure, Description: c.FailedCheck}
	}
	return forge.Status{State: forge.StatusPending, Description: "Waiting for its own required checks"}
}
