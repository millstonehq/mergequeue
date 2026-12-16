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

// report tells people what the tick did. It returns nothing: a failure here is logged through
// note and never reaches the queue's progress (DESIGN.md guarantee 4).
func report(ctx context.Context, q Queue, changes []forge.Change, prev, next machine.Record, merged []machine.Member, runs *ci.Runs, reason string, note func(string, error)) {
	changed := !equal(prev, next)
	// merged comes from the landing itself, not from the labelled changes: a PR the forge
	// already shows as merged, or one whose label the batch renamed, is still told and closed.
	published := prev.Head
	if prev.Candidate != nil {
		published = prev.Candidate.Head
	}
	for _, m := range merged {
		note("status", q.Forge.SetStatus(ctx, m.Head, forge.Status{State: forge.StatusSuccess, Description: "Merged by the merge queue"}))
		if q.Config.LandViaAPI {
			continue
		}
		marker := fmt.Sprintf("<!-- mq merged %s -->", m.Head)
		note("comment", q.Forge.Comment(ctx, m.ID, marker, fmt.Sprintf("%s\nMerged by the merge queue in %s.", marker, published)))
		if q.Method == forge.Squash {
			note("close", q.Forge.Close(ctx, m.ID))
		}
	}
	for _, c := range changes {
		ex, out := next.Excluded[c.ID]
		if !out || ex.Head != c.Head {
			continue
		}
		if ex.Reason == "merged" {
			continue
		}
		marker := fmt.Sprintf("<!-- mq %s %d -->", ex.Head, ex.At.Unix())
		// changes holds only labelled PRs, so a removal is reported on every tick until its
		// label is gone, including one recorded on a tick whose reads or reports failed. With
		// the label time unknown, prune cannot see a relabel, and the label may be the author's.
		if c.LabeledAt.IsZero() {
			continue
		}
		body := fmt.Sprintf("%s\nRemoved from the merge queue: %s.\n\nAdd the label again when it is ready to merge.", marker, ex.Reason)
		note("comment", q.Forge.Comment(ctx, c.ID, marker, body))
		note("remove label", q.Forge.RemoveLabel(ctx, c.ID))
	}

	position := 0
	for _, c := range changes {
		status := forge.Status{State: forge.StatusPending}
		inBatch := slices.ContainsFunc(next.Members, func(m machine.Member) bool { return m.ID == c.ID && m.Head == c.Head })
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
		case c.LabeledAt.IsZero():
			status.Description = labelTimeUnread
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
			// An unreadable label time is shown while it lasts and replaced once it reads.
			unread := c.LabeledAt.IsZero() || c.QueueStatus.Description == labelTimeUnread
			if status == c.QueueStatus || (!unread && (c.Ready || excluded || inBatch ||
				(c.FailedCheck == "" && c.QueueStatus.State != forge.StatusFailure))) {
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

// labelTimeUnread is the status of a labelled PR whose label event cannot be read. mq
// admits a head only at a known label time, so the PR waits until it reads.
const labelTimeUnread = "Cannot read when it was labeled; if this lasts, remove and add the label again"

func requiredChecksStatus(c forge.Change) forge.Status {
	if c.FailedCheck != "" {
		return forge.Status{State: forge.StatusFailure, Description: c.FailedCheck}
	}
	return forge.Status{State: forge.StatusPending, Description: "Waiting for its own required checks"}
}
