// Package forge is the interface to the code host.
package forge

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/millstonehq/mergequeue/internal/machine"
)

// ErrNotFastForward is returned when a ref update would not be a fast-forward of the ref's
// current commit: someone else moved it first.
var ErrNotFastForward = errors.New("not a fast-forward")

type MergeMethod string

const (
	Merge  MergeMethod = "merge" // one merge commit per change; GitHub marks the PR merged
	Squash MergeMethod = "squash"
	Rebase MergeMethod = "rebase"
)

// ErrMergeRefused marks a permanent refusal. Other errors leave Publishing
// pending so the next tick can consult the forge again.
var ErrMergeRefused = errors.New("merge refused")

// MemberMerger is the capability used by API landing.
type MemberMerger interface {
	// LandMember reports whether the member is merged into the base branch.
	// When checkOnly is true it only reads the forge's state.
	LandMember(ctx context.Context, member machine.Member, method MergeMethod, checkOnly bool) (bool, error)
}

// PermanentMergeError reports whether a forge response permanently refused a merge.
func PermanentMergeError(status int) bool {
	return status >= 400 && status < 500 && status != 429 && status != 408
}

// Forge is every code-host call the queue makes. Reads and progress effects are used by the
// executor; reporting calls are used only by the reporter, whose errors never stop a tick.
//
// Every write is safe to repeat: a second call with the same arguments leaves the same state.
type Forge interface {
	// Main returns the base branch head.
	Main(ctx context.Context) (string, error)
	// Changes lists open PRs targeting the base branch that carry the queue label.
	Changes(ctx context.Context) ([]Change, error)
	// Readiness reads one listed head. GitLab also needs its merge request ID.
	Readiness(ctx context.Context, head machine.Member) (Checks, error)

	// ReadRecord returns the queue record from the mq/state branch and the commit holding it,
	// or nil data and "" when the branch does not exist.
	ReadRecord(ctx context.Context) (data []byte, commit string, err error)
	// WriteRecord commits data as the record with prev as parent and moves mq/state to it
	// without force. It returns ErrNotFastForward when mq/state is no longer prev. prev ""
	// creates the branch, and fails the same way if it already exists.
	WriteRecord(ctx context.Context, data []byte, prev, message string) (commit string, err error)

	// BuildBatch makes base plus one commit per member (method decides merge or squash), in
	// order, and pushes it as mq/batch-<first 16 hex of key>. If that branch already holds a
	// build of key, it returns its head without building. A member whose commit cannot be
	// applied is returned as Build.Conflict and nothing is pushed. In squash mode, a member
	// whose commit would leave the tree unchanged is returned as Build.AlreadyMerged and
	// nothing is pushed.
	BuildBatch(ctx context.Context, key, base string, members []machine.Member, method MergeMethod) (machine.Build, error)
	// BuildCandidate makes the commits BuildBatch would make on base and leaves them on the
	// scratch branch mq/tmp-<first 16 hex of key>. It pushes no batch branch, so no CI
	// starts.
	BuildCandidate(ctx context.Context, key, base string, members []machine.Member, method MergeMethod) (machine.Build, error)
	// Tree lists every leaf of commit's tree. It returns ErrIncomplete when the listing is
	// cut short.
	Tree(ctx context.Context, commit string) ([]Entry, error)
	// Contains reports whether descendant is ancestor or has ancestor in its history.
	Contains(ctx context.Context, ancestor, descendant string) (bool, error)
	// FastForward moves the base branch from base to head without force. It returns
	// ErrNotFastForward when the base branch is no longer base. Moving to a head the branch
	// already points at succeeds.
	FastForward(ctx context.Context, base, head string) error

	// Reporting.
	SetStatus(ctx context.Context, sha string, status Status) error
	// Comment posts body on PR id unless a comment containing marker is already there.
	Comment(ctx context.Context, id int, marker, body string) error
	RemoveLabel(ctx context.Context, id int) error
	// Close closes PR id; used for squash-merged changes, after Comment links the commit.
	Close(ctx context.Context, id int) error
	// UpsertIssue creates or edits the one open issue with this title; open false closes it.
	UpsertIssue(ctx context.Context, title, body string, open bool) error
	// DeleteBranches deletes mq/batch-* branches other than keep.
	DeleteBranches(ctx context.Context, keep string) error
}

// Change carries the machine input and the status information used by the reporter.
type Change struct {
	machine.Change

	QueueStatus Status
}

type StatusState string

const (
	StatusPending StatusState = "pending"
	StatusSuccess StatusState = "success"
	StatusFailure StatusState = "failure"
)

// Status is the "merge queue" commit status on a labeled PR's head.
type Status struct {
	State       StatusState
	Description string // at most 140 characters
	URL         string
}

// Checks separates forge evidence from the queue clock. Only missing checks expire.
type Checks struct {
	Result  machine.Readiness
	Missing []MissingCheck
}
type MissingCheck struct {
	Name       string
	LastChange time.Time
}

func (c Checks) At(label, now time.Time, within time.Duration) machine.Readiness {
	if c.Result.State == machine.Red {
		return c.Result
	}
	for _, m := range c.Missing {
		start := label
		if m.LastChange.After(start) {
			start = m.LastChange
		}
		if now.Sub(start) > within {
			return machine.Readiness{State: machine.Red, Reason: fmt.Sprintf("required check %s has had no run for %s", m.Name, within)}
		}
	}
	if len(c.Missing) > 0 {
		return machine.Readiness{State: machine.Pending}
	}
	return c.Result
}
