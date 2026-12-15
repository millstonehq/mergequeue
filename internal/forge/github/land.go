package github

import (
	"context"
	"errors"
	"fmt"

	gh "github.com/google/go-github/v93/github"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

var _ forge.MemberMerger = (*Forge)(nil)

func (f *Forge) LandMember(ctx context.Context, member machine.Member, method forge.MergeMethod, checkOnly bool) (bool, error) {
	pr, resp, err := f.api.PullRequests.Get(ctx, f.owner, f.repo, member.ID)
	if err != nil {
		return false, mergeError(resp, err)
	}
	if pr.GetBase().GetRef() != f.cfg.BaseBranch {
		return false, fmt.Errorf("%w: the pull request targets another branch", forge.ErrMergeRefused)
	}
	if pr.GetMerged() {
		return true, nil
	}
	if checkOnly {
		return false, nil
	}
	if pr.GetState() != "open" || !hasLabel(pr, f.cfg.Label) {
		return false, fmt.Errorf("%w: the pull request is no longer queued", forge.ErrMergeRefused)
	}

	result, resp, err := f.push.PullRequests.Merge(ctx, f.owner, f.repo, member.ID, pr.GetBody(), &gh.PullRequestOptions{
		CommitTitle: fmt.Sprintf("%s (#%d)", pr.GetTitle(), member.ID),
		SHA:         member.Head, MergeMethod: string(method), DontDefaultIfBlank: true,
	})
	if err != nil {
		return false, mergeError(resp, err)
	}
	if !result.GetMerged() {
		return false, fmt.Errorf("%w: %s", forge.ErrMergeRefused, result.GetMessage())
	}
	return true, nil
}

func mergeError(resp *gh.Response, err error) error {
	var primary *gh.RateLimitError
	var secondary *gh.AbuseRateLimitError
	if !errors.As(err, &primary) && !errors.As(err, &secondary) && forge.PermanentMergeError(status(resp)) {
		return fmt.Errorf("%w: %v", forge.ErrMergeRefused, err)
	}
	return err
}
