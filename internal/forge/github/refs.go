package github

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	gh "github.com/google/go-github/v93/github"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

const (
	stateBranch = "mq/state"
	recordFile  = "record.json"
	batchPrefix = "mq/batch-"
	tmpPrefix   = "mq/tmp-"
	keyTrailer  = "mq-batch: "
)

// GitHub's 422 messages for a non-force update that is not a fast-forward, a create of a ref
// that exists, and an update or delete of a ref that does not.
const (
	notFastForward = "not a fast forward"
	alreadyExists  = "already exists"
	doesNotExist   = "does not exist"
)

func (f *Forge) ReadRecord(ctx context.Context) ([]byte, string, error) {
	commit, err := f.head(ctx, stateBranch)
	if err != nil || commit == "" {
		return nil, "", err
	}
	file, _, _, err := f.api.Repositories.GetContents(ctx, f.owner, f.repo, recordFile, &gh.RepositoryContentGetOptions{Ref: commit})
	if err != nil {
		return nil, "", err
	}
	if file == nil {
		return nil, "", fmt.Errorf("%s on %s is not a file", recordFile, stateBranch)
	}
	content, err := file.GetContent()
	if err != nil {
		return nil, "", err
	}
	return []byte(content), commit, nil
}

func (f *Forge) WriteRecord(ctx context.Context, data []byte, prev, message string) (string, error) {
	blob, _, err := f.push.Git.CreateBlob(ctx, f.owner, f.repo, gh.Blob{
		Content: base64.StdEncoding.EncodeToString(data), Encoding: gh.Ptr("base64"),
	})
	if err != nil {
		return "", err
	}
	tree, _, err := f.push.Git.CreateTree(ctx, f.owner, f.repo, "", []*gh.TreeEntry{{
		Path: gh.Ptr(recordFile), Mode: gh.Ptr("100644"), Type: gh.Ptr("blob"), SHA: blob.SHA,
	}})
	if err != nil {
		return "", err
	}
	var parents []string
	if prev != "" {
		parents = []string{prev}
		// Identical updates in one second could produce the same commit.
		// Updating a ref to its current SHA succeeds for both writers.
		message += "\n\nmq-nonce: " + rand.Text()
	}
	commit, err := f.commit(ctx, tree.GetSHA(), parents, message, nil, nil)
	if err != nil {
		return "", err
	}
	if prev == "" {
		_, resp, err := f.push.Git.CreateRef(ctx, f.owner, f.repo, gh.CreateRef{Ref: "refs/heads/" + stateBranch, SHA: commit})
		if refused(resp, err, alreadyExists) {
			return "", forge.ErrNotFastForward
		}
		return commit, err
	}
	_, resp, err := f.push.Git.UpdateRef(ctx, f.owner, f.repo, "heads/"+stateBranch, gh.UpdateRef{SHA: commit, Force: gh.Ptr(false)})
	if refused(resp, err, notFastForward, doesNotExist) {
		return "", forge.ErrNotFastForward
	}
	return commit, err
}

func (f *Forge) commit(ctx context.Context, tree string, parents []string, message string, author, committer *gh.CommitAuthor) (string, error) {
	c := gh.Commit{Author: author, Committer: committer, Message: gh.Ptr(message), Tree: &gh.Tree{SHA: gh.Ptr(tree)}}
	for _, p := range parents {
		c.Parents = append(c.Parents, &gh.Commit{SHA: gh.Ptr(p)})
	}
	created, _, err := f.push.Git.CreateCommit(ctx, f.owner, f.repo, c, nil)
	if err != nil {
		return "", err
	}
	if created.GetSHA() == "" {
		return "", fmt.Errorf("GitHub returned no commit id")
	}
	return created.GetSHA(), nil
}

func (f *Forge) FastForward(ctx context.Context, base, head string) error {
	_, resp, err := f.push.Git.UpdateRef(ctx, f.owner, f.repo, "heads/"+f.cfg.BaseBranch, gh.UpdateRef{SHA: head, Force: gh.Ptr(false)})
	if !refused(resp, err, notFastForward) {
		return err
	}
	current, readErr := f.head(ctx, f.cfg.BaseBranch)
	if readErr == nil && current == head {
		return nil
	}
	return forge.ErrNotFastForward
}

func (f *Forge) Contains(ctx context.Context, ancestor, descendant string) (bool, error) {
	cmp, _, err := f.api.Repositories.CompareCommits(ctx, f.owner, f.repo, ancestor, descendant, &gh.ListOptions{PerPage: 1})
	if err != nil {
		return false, err
	}
	switch cmp.GetStatus() {
	case "ahead", "identical":
		return true, nil
	case "behind", "diverged":
		return false, nil
	}
	return false, fmt.Errorf("comparing %s with %s: unknown status %q", ancestor, descendant, cmp.GetStatus())
}

// setBranch points branch at sha, creating it or moving it with force. The queue owns
// every branch it calls this for.
func (f *Forge) setBranch(ctx context.Context, branch, sha string) error {
	_, resp, err := f.push.Git.CreateRef(ctx, f.owner, f.repo, gh.CreateRef{Ref: "refs/heads/" + branch, SHA: sha})
	if !refused(resp, err, alreadyExists) {
		return err
	}
	_, _, err = f.push.Git.UpdateRef(ctx, f.owner, f.repo, "heads/"+branch, gh.UpdateRef{SHA: sha, Force: gh.Ptr(true)})
	return err
}

func (f *Forge) deleteBranch(ctx context.Context, branch string) error {
	resp, err := f.push.Git.DeleteRef(ctx, f.owner, f.repo, "heads/"+branch)
	if status(resp) == http.StatusNotFound || refused(resp, err, doesNotExist) {
		return nil
	}
	return err
}

func (f *Forge) DeleteBranches(ctx context.Context, keep string) error {
	keep = strings.TrimPrefix(keep, "refs/heads/")
	var errs []error
	for _, prefix := range []string{batchPrefix, tmpPrefix} {
		refs, _, err := f.api.Git.ListMatchingRefs(ctx, f.owner, f.repo, "heads/"+prefix)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, ref := range refs {
			name := strings.TrimPrefix(ref.GetRef(), "refs/heads/")
			if name == keep || !strings.HasPrefix(name, prefix) {
				continue
			}
			if err := f.deleteBranch(ctx, name); err != nil {
				errs = append(errs, fmt.Errorf("delete %s: %w", name, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (f *Forge) BuildBatch(ctx context.Context, key, base string, members []machine.Member, method forge.MergeMethod) (machine.Build, error) {
	if len(members) == 0 || len(key) < 16 || base == "" {
		return machine.Build{}, fmt.Errorf("a batch needs a key, a base and at least one member")
	}
	if method != forge.Merge && method != forge.Squash {
		return machine.Build{}, fmt.Errorf("unknown merge method %q", method)
	}
	branch := machine.BatchBranch(key)
	existing, err := f.buildPrefix(ctx, branch, key, base, len(members))
	if err != nil || existing.complete(len(members)) {
		return existing.build(), err
	}
	tmp := tmpPrefix + key[:16]
	build, err := f.buildOn(ctx, tmp, key, base, members, method)
	if err != nil {
		// Leave completed members on tmp for the next tick.
		return build, err
	}
	// A scratch branch left behind by a failed delete is removed by DeleteBranches.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		f.deleteBranch(cleanup, tmp)
	}()
	if build.Head == "" {
		return build, nil
	}
	if err := f.setBranch(ctx, branch, build.Head); err != nil {
		return machine.Build{}, err
	}
	return build, nil
}

func (f *Forge) BuildCandidate(ctx context.Context, key, base string, members []machine.Member, method forge.MergeMethod) (machine.Build, error) {
	if len(members) == 0 || len(key) < 16 || base == "" {
		return machine.Build{}, fmt.Errorf("a candidate needs a key, a base and at least one member")
	}
	if method != forge.Merge && method != forge.Squash {
		return machine.Build{}, fmt.Errorf("unknown merge method %q", method)
	}
	// The scratch branch stays until DeleteBranches, so the candidate's commits are reachable
	// when the fast-forward to them runs.
	tmp := tmpPrefix + key[:16]
	return f.buildOn(ctx, tmp, key, base, members, method)
}

// buildOn makes base plus one commit per member on the scratch branch tmp. Each member is
// merged there only to have GitHub compute the merged tree; the commit is then made from
// that tree, so its message and parents are the queue's own.
func (f *Forge) buildOn(ctx context.Context, tmp, key, base string, members []machine.Member, method forge.MergeMethod) (machine.Build, error) {
	prefix, err := f.buildPrefix(ctx, tmp, key, base, len(members))
	if err != nil || prefix.complete(len(members)) {
		return prefix.build(), err
	}
	commits := prefix.commits
	tip := base
	if len(commits) > 0 {
		tip = commits[len(commits)-1]
	}
	// Drop any merge that GitHub made before the tick could replace it.
	if err := f.setBranch(ctx, tmp, tip); err != nil {
		return machine.Build{}, err
	}
	first, _, err := f.api.Git.GetCommit(ctx, f.owner, f.repo, base)
	if err != nil {
		return machine.Build{}, err
	}
	tipTree := prefix.tree
	if len(commits) == 0 {
		tipTree = first.GetTree().GetSHA()
	}
	var committer *gh.CommitAuthor
	for _, m := range members[len(commits):] {
		merged, resp, err := f.push.Repositories.Merge(ctx, f.owner, f.repo, gh.RepositoryMergeRequest{Base: tmp, Head: m.Head})
		if status(resp) == http.StatusConflict {
			return machine.Build{Conflict: m.ID}, nil
		}
		if err != nil {
			return machine.Build{}, fmt.Errorf("merge #%d: %w", m.ID, err)
		}
		tree := merged.GetCommit().GetTree().GetSHA()
		if status(resp) == http.StatusNoContent {
			// The tip already contains the member's head: its tree is unchanged.
			tree = tipTree
		}
		if tree == "" {
			return machine.Build{}, fmt.Errorf("GitHub returned no tree merging #%d", m.ID)
		}
		// A squash commit that changes nothing would publish the change a second time.
		if method == forge.Squash && tree == tipTree {
			return machine.Build{AlreadyMerged: m.ID}, nil
		}
		pr, _, err := f.api.PullRequests.Get(ctx, f.owner, f.repo, m.ID)
		if err != nil {
			return machine.Build{}, err
		}
		// Every commit carries the key, so a build under a new key never reproduces an
		// earlier build's commits, and results keyed on a commit cannot carry over.
		message, parents := commitFor(method, m, pr, tip)
		if committer == nil {
			committer, err = f.queueIdentity(ctx, first)
			if err != nil {
				return machine.Build{}, err
			}
		}
		author, sourceCommits, err := f.authorship(ctx, pr, base, m.Head, committer.Date)
		if err != nil {
			return machine.Build{}, fmt.Errorf("resolve author of #%d: %w", m.ID, err)
		}
		message = addCoauthors(message, pr.GetUser().GetID(), author, sourceCommits)
		sha, err := f.commit(ctx, tree, parents, withTrailer(message, keyTrailer+key), author, committer)
		if err != nil {
			return machine.Build{}, err
		}
		if _, _, err := f.push.Git.UpdateRef(ctx, f.owner, f.repo, "heads/"+tmp, gh.UpdateRef{SHA: sha, Force: gh.Ptr(true)}); err != nil {
			return machine.Build{}, err
		}
		tip, tipTree = sha, tree
		commits = append(commits, sha)
	}
	return machine.Build{Head: tip, Commits: commits}, nil
}

func (f *Forge) Tree(ctx context.Context, commit string) ([]forge.Entry, error) {
	c, _, err := f.api.Git.GetCommit(ctx, f.owner, f.repo, commit)
	if err != nil {
		return nil, err
	}
	t, _, err := f.api.Git.GetTree(ctx, f.owner, f.repo, c.GetTree().GetSHA(), true)
	if err != nil {
		return nil, err
	}
	if t.GetTruncated() {
		return nil, forge.ErrIncomplete
	}
	var out []forge.Entry
	for _, e := range t.Entries {
		// A directory is implied by the leaves under it.
		if e.GetType() == "tree" {
			continue
		}
		out = append(out, forge.Entry{Path: e.GetPath(), Mode: e.GetMode(), Type: e.GetType(), SHA: e.GetSHA()})
	}
	return out, nil
}

// commitFor returns the message and parents of member m's batch commit on top of tip. Both
// methods write the same message, the PR title with its number and the description, so the
// first-parent history reads the same either way and checks that read the batch's commit
// messages see what the author declared. A merge commit also has the PR head as a parent,
// which is what makes GitHub mark the PR merged.
func commitFor(method forge.MergeMethod, m machine.Member, pr *gh.PullRequest, tip string) (string, []string) {
	message := fmt.Sprintf("%s (#%d)", pr.GetTitle(), m.ID)
	if body := strings.TrimSpace(strings.ReplaceAll(pr.GetBody(), "\r\n", "\n")); body != "" {
		message += "\n\n" + body
	}
	if method == forge.Merge {
		return message, []string{tip, m.Head}
	}
	return message, []string{tip}
}

// withTrailer adds trailer to the message's trailer block, starting one if the last
// paragraph is not already a block of trailers.
func withTrailer(message, trailer string) string {
	message = strings.TrimRight(message, "\n")
	paragraphs := strings.Split(message, "\n\n")
	if len(paragraphs) > 1 && isTrailerBlock(paragraphs[len(paragraphs)-1]) {
		return message + "\n" + trailer
	}
	return message + "\n\n" + trailer
}

func isTrailerBlock(paragraph string) bool {
	for line := range strings.SplitSeq(paragraph, "\n") {
		token, _, ok := strings.Cut(line, ": ")
		if !ok || token == "" || strings.ContainsAny(token, " \t") {
			return false
		}
	}
	return true
}

func hasTrailer(message, trailer string) bool {
	paragraphs := strings.Split(strings.TrimRight(message, "\n"), "\n\n")
	return slices.Contains(strings.Split(paragraphs[len(paragraphs)-1], "\n"), trailer)
}

type buildPrefix struct {
	head    string
	commits []string
	tree    string
}

func (p buildPrefix) complete(n int) bool {
	return len(p.commits) == n && p.head == p.commits[n-1]
}

func (p buildPrefix) build() machine.Build {
	return machine.Build{Head: p.head, Commits: p.commits}
}

// buildPrefix finds consecutive member commits directly above base, oldest first.
// One extra read allows for a GitHub merge at the tip of an interrupted build.
func (f *Forge) buildPrefix(ctx context.Context, branch, key, base string, n int) (buildPrefix, error) {
	head, err := f.head(ctx, branch)
	if err != nil || head == "" {
		return buildPrefix{}, err
	}
	p := buildPrefix{head: head}
	sha := head
	for range n + 1 {
		if sha == base {
			break
		}
		c, _, err := f.api.Git.GetCommit(ctx, f.owner, f.repo, sha)
		if err != nil {
			return buildPrefix{}, err
		}
		if len(c.Parents) == 0 {
			return buildPrefix{}, nil
		}
		if hasTrailer(c.GetMessage(), keyTrailer+key) {
			if len(p.commits) == 0 {
				p.tree = c.GetTree().GetSHA()
			}
			p.commits = append(p.commits, sha)
		} else {
			p.commits = nil
		}
		sha = c.Parents[0].GetSHA()
	}
	if sha != base || len(p.commits) > n {
		return buildPrefix{}, nil
	}
	slices.Reverse(p.commits)
	return p, nil
}
