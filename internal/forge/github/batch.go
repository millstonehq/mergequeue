package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/millstonehq/mergequeue/internal/core"
)

const batchPrefix = "mq/batch-"

type ref struct {
	Ref    string `json:"ref"`
	Object struct {
		SHA string `json:"sha"`
	} `json:"object"`
}

type commit struct {
	SHA     string `json:"sha"`
	Message string `json:"message"`
	Tree    struct {
		SHA string `json:"sha"`
	} `json:"tree"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
	Committer struct {
		Date time.Time `json:"date"`
	} `json:"committer"`
}

func branchPath(branch string) string {
	return "/git/refs/heads/" + url.PathEscape(branch)
}

func (f *Forge) branchHead(ctx context.Context, branch string) (string, error) {
	var result ref
	_, err := f.api.Request(ctx, http.MethodGet, "/git/ref/heads/"+url.PathEscape(branch), nil, &result)
	return result.Object.SHA, err
}

func (f *Forge) readCommit(ctx context.Context, sha string) (commit, error) {
	var result commit
	_, err := f.api.Request(ctx, http.MethodGet, "/git/commits/"+url.PathEscape(sha), nil, &result)
	return result, err
}

func (f *Forge) OpenBatch(ctx context.Context) (*core.Batch, error) {
	batch, _, err := f.openBatch(ctx)
	return batch, err
}

func (f *Forge) openBatch(ctx context.Context) (*core.Batch, string, error) {
	refs, err := list[ref](ctx, f.api, "/git/matching-refs/heads/"+batchPrefix+"?per_page=100")
	if err != nil || len(refs) == 0 {
		return nil, "", err
	}
	if len(refs) != 1 {
		return nil, "", fmt.Errorf("found %d open batch branches", len(refs))
	}
	batch := &core.Batch{Branch: strings.TrimPrefix(refs[0].Ref, "refs/heads/")}
	var candidate string
	for sha := refs[0].Object.SHA; sha != batch.Base || batch.Base == ""; {
		c, err := f.readCommit(ctx, sha)
		if err != nil {
			return nil, "", err
		}
		cut := strings.LastIndex(c.Message, "\n\n")
		fields := strings.Fields(c.Message[cut+1:])
		if cut < 0 || len(fields) != 7 || fields[0] != "Mq-Base:" || fields[2] != "Mq-Candidate:" ||
			fields[4] != "Mq-Change:" || len(c.Parents) != 1 || c.Parents[0].SHA == "" {
			return nil, "", fmt.Errorf("invalid batch commit %s", sha)
		}
		id, err := strconv.Atoi(fields[5])
		if err != nil || id <= 0 {
			return nil, "", fmt.Errorf("invalid change id in batch commit %s", sha)
		}
		if batch.Base == "" {
			batch.Base = fields[1]
			candidate = fields[3]
		} else if batch.Base != fields[1] || candidate != fields[3] {
			return nil, "", fmt.Errorf("inconsistent batch metadata on commit %s", sha)
		}
		batch.Members = append(batch.Members, core.Member{ID: id, Head: fields[6], Commit: sha})
		batch.CreatedAt = c.Committer.Date
		sha = c.Parents[0].SHA
	}
	slices.Reverse(batch.Members)
	batch.Key = core.BatchKey(batch.Base, batch.Members)
	if batch.Branch != batchPrefix+batch.Key[:16] {
		return nil, "", fmt.Errorf("batch branch %s does not match its commits", batch.Branch)
	}
	return batch, candidate, nil
}

func (c *Client) createBranch(ctx context.Context, branch, sha string) (int, error) {
	return c.pushRequest(ctx, http.MethodPost, "/git/refs", map[string]string{"ref": "refs/heads/" + branch, "sha": sha}, nil)
}

// CreateBranch creates a ref or accepts an existing ref at the same commit.
func (c *Client) CreateBranch(ctx context.Context, branch, sha string) error {
	status, err := c.createBranch(ctx, branch, sha)
	if status == http.StatusUnprocessableEntity {
		var existing ref
		_, check := c.Request(ctx, http.MethodGet, "/git/ref/heads/"+url.PathEscape(branch), nil, &existing)
		if check == nil && existing.Object.SHA == sha {
			return nil
		}
	}
	return err
}

func (c *Client) DeleteBranch(ctx context.Context, branch string) error {
	status, err := c.pushRequest(ctx, http.MethodDelete, branchPath(branch), nil, nil)
	if status == http.StatusNotFound {
		return nil
	}
	if status == http.StatusUnprocessableEntity {
		var existing ref
		check, _ := c.Request(ctx, http.MethodGet, "/git/ref/heads/"+url.PathEscape(branch), nil, &existing)
		if check == http.StatusNotFound {
			return nil
		}
	}
	return err
}

func (f *Forge) DeleteBatch(ctx context.Context, b *core.Batch) error {
	if !strings.HasPrefix(b.Branch, batchPrefix) {
		return fmt.Errorf("invalid batch branch %q", b.Branch)
	}
	return f.api.DeleteBranch(ctx, b.Branch)
}

func (f *Forge) BuildBatch(ctx context.Context, base string, members []core.Member) (_ *core.Batch, _ []int, err error) {
	if len(members) == 0 {
		return nil, nil, nil
	}
	candidate := core.BatchKey(base, members)
	open, original, err := f.openBatch(ctx)
	if err != nil {
		return nil, nil, err
	}
	if open != nil {
		if original == candidate {
			conflicts := omittedMembers(open, members)
			return open, conflicts, nil
		}
		return nil, nil, fmt.Errorf("batch %s is already open", open.Branch)
	}
	scratch := "mq/stage-" + candidate[:16]
	status, err := f.api.createBranch(ctx, scratch, base)
	if err != nil && status != http.StatusUnprocessableEntity {
		return nil, nil, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if cleanErr := f.api.DeleteBranch(cleanup, scratch); err == nil && cleanErr != nil {
			err = cleanErr
		}
	}()
	batch := &core.Batch{Base: base}
	var conflicts []int
	tip := base
	for _, member := range members {
		_, err := f.api.pushRequest(ctx, http.MethodPatch, branchPath(scratch), map[string]any{"sha": tip, "force": true}, nil)
		if err != nil {
			return nil, nil, err
		}
		// POST /merges answers with the repository commit shape: the tree is under commit.tree.
		var merged struct {
			Commit struct {
				Tree struct {
					SHA string `json:"sha"`
				} `json:"tree"`
			} `json:"commit"`
		}
		status, err := f.api.pushRequest(ctx, http.MethodPost, "/merges", map[string]string{"base": scratch, "head": member.Head}, &merged)
		if status == http.StatusConflict {
			conflicts = append(conflicts, member.ID)
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		tree := merged.Commit.Tree.SHA
		if status == http.StatusNoContent {
			current, err := f.readCommit(ctx, tip)
			if err != nil {
				return nil, nil, err
			}
			tree = current.Tree.SHA
		}
		if tree == "" {
			return nil, nil, fmt.Errorf("GitHub returned no tree merging %s for #%d", member.Head, member.ID)
		}
		var pr pull
		if _, err := f.api.Request(ctx, http.MethodGet, fmt.Sprintf("/pulls/%d", member.ID), nil, &pr); err != nil {
			return nil, nil, err
		}
		// The description rides along, as in the PR, so checks that read the batch's commit
		// messages see what the author declared there (an intended revert, for example).
		message := fmt.Sprintf("%s (#%d)\n\n", pr.Title, member.ID)
		if body := strings.TrimSpace(strings.ReplaceAll(pr.Body, "\r\n", "\n")); body != "" {
			message += body + "\n\n"
		}
		message += fmt.Sprintf("Mq-Base: %s\nMq-Candidate: %s\nMq-Change: %d %s", base, candidate, member.ID, member.Head)
		var squash commit
		_, err = f.api.pushRequest(ctx, http.MethodPost, "/git/commits", map[string]any{
			"message": message, "tree": tree, "parents": []string{tip},
		}, &squash)
		if err != nil {
			return nil, nil, err
		}
		if squash.SHA == "" || squash.Committer.Date.IsZero() {
			return nil, nil, fmt.Errorf("GitHub returned an incomplete squash commit")
		}
		member.Commit = squash.SHA
		tip = squash.SHA
		batch.Members = append(batch.Members, member)
		if batch.CreatedAt.IsZero() {
			batch.CreatedAt = squash.Committer.Date
		}
	}
	if len(batch.Members) == 0 {
		return nil, conflicts, nil
	}
	batch.Key = core.BatchKey(base, batch.Members)
	batch.Branch = batchPrefix + batch.Key[:16]
	if _, err := f.api.createBranch(ctx, batch.Branch, tip); err != nil {
		return nil, nil, err
	}
	return batch, conflicts, nil
}

func omittedMembers(batch *core.Batch, requested []core.Member) []int {
	var omitted []int
	matched := 0
	for _, member := range requested {
		if matched < len(batch.Members) && member.ID == batch.Members[matched].ID && member.Head == batch.Members[matched].Head {
			matched++
		} else {
			omitted = append(omitted, member.ID)
		}
	}
	return omitted
}
