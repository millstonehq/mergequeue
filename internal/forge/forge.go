// Package forge is the interface to the code host: GitHub or GitLab.
package forge

import (
	"context"

	"github.com/millstonehq/mergequeue/internal/core"
)

// Forge carries out every code-host read and write the queue needs. Every write is safe to
// repeat: a second call with the same arguments leaves the same state and returns nil.
type Forge interface {
	// Changes lists open changes targeting the base branch that carry the queue label.
	Changes(ctx context.Context) ([]core.Change, error)
	// BaseHead returns the base branch head SHA.
	BaseHead(ctx context.Context) (string, error)
	// ChangedPaths lists the paths changed on the base branch between from and to.
	ChangedPaths(ctx context.Context, from, to string) ([]string, error)
	// OpenBatch returns the open batch branch, or nil.
	OpenBatch(ctx context.Context) (*core.Batch, error)
	// BuildBatch pushes a batch branch: base plus one squash commit per member, in order.
	// It returns the batch and the ids of members whose squash conflicted, which it left out.
	BuildBatch(ctx context.Context, base string, members []core.Member) (*core.Batch, []int, error)
	// DeleteBatch deletes the batch branch.
	DeleteBatch(ctx context.Context, b *core.Batch) error
	// Merge squash-merges change id, refusing unless its head is still head.
	// When the forge refuses, it returns merged=false, the forge's reason, and no error.
	Merge(ctx context.Context, id int, head string) (merged bool, reason string, err error)
	// Merged reports whether change id is already merged.
	Merged(ctx context.Context, id int) (bool, error)
	// Eject removes the queue label from change id and posts comment.
	Eject(ctx context.Context, id int, comment string) error
	// FileIssue opens an issue with this title, or comments on the open one with this title.
	FileIssue(ctx context.Context, title, body string, labels []string) error
}
