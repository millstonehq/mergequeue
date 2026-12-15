package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
	sdk "gitlab.com/gitlab-org/api/client-go"
)

var _ forge.MemberMerger = (*Forge)(nil)

func (f *Forge) LandMember(ctx context.Context, member machine.Member, method forge.MergeMethod, checkOnly bool) (bool, error) {
	mr, resp, err := f.api.MergeRequests.GetMergeRequest(f.cfg.Project, int64(member.ID), nil, sdk.WithContext(ctx))
	if err != nil {
		return false, mergeError(resp, err)
	}
	if mr.TargetBranch != f.cfg.BaseBranch {
		return false, fmt.Errorf("%w: the merge request targets another branch", forge.ErrMergeRefused)
	}
	if mr.State == "merged" {
		return true, nil
	}
	if checkOnly {
		return false, nil
	}
	if mr.State != "opened" || !slices.Contains(mr.Labels, f.cfg.Label) {
		return false, fmt.Errorf("%w: the merge request is no longer queued", forge.ErrMergeRefused)
	}

	mr, resp, err = f.api.MergeRequests.AcceptMergeRequest(f.cfg.Project, int64(member.ID), &sdk.AcceptMergeRequestOptions{
		SHA: sdk.Ptr(member.Head), Squash: sdk.Ptr(method == forge.Squash),
	}, sdk.WithContext(ctx), sdk.WithRequestRetry(func(context.Context, *http.Response, error) (bool, error) {
		return false, nil // Publishing retries after consulting the forge again.
	}))
	if err != nil {
		return false, mergeError(resp, err)
	}
	if mr.State == "merged" {
		return true, nil
	}
	if mr.MergeError != "" {
		return false, fmt.Errorf("%w: %s", forge.ErrMergeRefused, mr.MergeError)
	}
	return false, errors.New("GitLab has yet to merge the request")
}

func mergeError(resp *sdk.Response, err error) error {
	if resp != nil && resp.Response != nil && forge.PermanentMergeError(resp.StatusCode) {
		return fmt.Errorf("%w: %v", forge.ErrMergeRefused, err)
	}
	return err
}
