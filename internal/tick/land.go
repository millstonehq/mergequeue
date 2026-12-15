package tick

import (
	"context"
	"errors"
	"fmt"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

func (q Queue) land(ctx context.Context, head string, members []machine.Member, checkOnly bool) (*machine.LandingResult, error) {
	for _, member := range members {
		merged, err := q.Merger.LandMember(ctx, member, q.Method, checkOnly)
		if errors.Is(err, forge.ErrMergeRefused) && !checkOnly {
			return &machine.LandingResult{RefusedID: member.ID, Reason: fmt.Sprintf("forge refused to merge #%d: %v", member.ID, err)}, nil
		}
		if err != nil {
			return nil, fmt.Errorf("#%d: %w", member.ID, err)
		}
		if !merged {
			return nil, nil
		}
	}
	main, err := q.Forge.Main(ctx)
	if err != nil {
		return nil, err
	}
	diffs, err := q.diff(ctx, head, main)
	if errors.Is(err, forge.ErrIncomplete) {
		return &machine.LandingResult{Reason: "merged; main's tree is too large to compare with the tested tree"}, nil
	}
	if err != nil {
		return nil, err
	}
	result := machine.LandingResult{Reason: "merged"}
	if d, found := forge.FirstNotIgnored(diffs, q.Ignore); found {
		result.Reason = fmt.Sprintf("merged; main differs from the tested tree at %q", d.Path)
	}
	return &result, nil
}
