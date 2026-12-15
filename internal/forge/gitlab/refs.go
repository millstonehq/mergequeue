package gitlab

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
	sdk "gitlab.com/gitlab-org/api/client-go"
)

const (
	stateBranch = "mq/state"
	recordFile  = "record.json"
	batchPrefix = "mq/batch-"
	tmpPrefix   = "mq/tmp-"
	keyTrailer  = "mq-batch: "
)

// ownedBranch matches exactly the branches this adapter creates and may delete.
var ownedBranch = regexp.MustCompile(`^refs/heads/mq/(batch|tmp)-[0-9a-f]{16}$`)

// update pushes one ref and classifies a failure by reading the ref again, not by parsing
// the refusal: a race lost inside receive-pack and a hook decline look alike.
//
// The ref at the wanted value is success (the response was lost). The ref away from the
// expected value is ErrNotFastForward: someone else moved it. Otherwise the push error
// stands: authentication, a hook, a protected branch.
func (f *Forge) update(ctx context.Context, skipCI bool, u refUpdate) error {
	pushErr := f.git.push(ctx, skipCI, u)
	if pushErr == nil {
		return nil
	}
	for attempt := 0; ; attempt++ {
		refs, err := f.git.remoteRefs(ctx, u.ref)
		switch current := refs[u.ref]; {
		case err != nil:
			return pushErr
		case current == u.new:
			return nil
		case current != u.old:
			return fmt.Errorf("%w: %s moved", forge.ErrNotFastForward, u.ref)
		case attempt == 3 || !lockRefused(pushErr):
			return pushErr
		}
		// The writer holding the ref's lock has not moved it yet.
		timer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return pushErr
		case <-timer.C:
		}
	}
}

// lockRefused reports a refusal that receive-pack also gives the loser of a race.
func lockRefused(err error) bool {
	m := err.Error()
	return strings.Contains(m, "cannot lock ref") || strings.Contains(m, "failed to lock") || strings.Contains(m, "failed to update ref")
}

func (f *Forge) Main(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.main(ctx)
}

func (f *Forge) main(ctx context.Context) (string, error) {
	sha, err := f.git.remoteHead(ctx, f.cfg.BaseBranch)
	if err != nil {
		return "", err
	}
	if sha == "" {
		return "", fmt.Errorf("base branch %s does not exist", f.cfg.BaseBranch)
	}
	// Later comparisons need the commit itself.
	return sha, f.git.ensure(ctx, sha)
}

func (f *Forge) ReadRecord(ctx context.Context) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	commit, err := f.git.remoteHead(ctx, stateBranch)
	if err != nil || commit == "" {
		return nil, "", err
	}
	if err := f.git.ensure(ctx, commit); err != nil {
		return nil, "", err
	}
	data, err := f.git.run(ctx, nil, "cat-file", "blob", commit+":"+recordFile)
	if err != nil {
		return nil, "", err
	}
	return []byte(data), commit, nil
}

func (f *Forge) WriteRecord(ctx context.Context, data []byte, prev, message string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	blob, err := f.git.run(ctx, strings.NewReader(string(data)), "hash-object", "-w", "--stdin")
	if err != nil {
		return "", err
	}
	tree, err := f.git.run(ctx, strings.NewReader("100644 blob "+strings.TrimSpace(blob)+"\t"+recordFile+"\n"), "mktree")
	if err != nil {
		return "", err
	}
	// Two writers with the same record, message and second would otherwise make the same
	// commit, and the second push would read as up to date: both would think they won.
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	var parents []string
	if prev != "" {
		if err := f.git.ensure(ctx, prev); err != nil {
			return "", err
		}
		parents = []string{prev}
	}
	commit, err := f.git.commit(ctx, strings.TrimSpace(tree), parents, message+"\n\nmq-nonce: "+hex.EncodeToString(nonce))
	if err != nil {
		return "", err
	}
	if err := f.update(ctx, true, refUpdate{ref: "refs/heads/" + stateBranch, old: prev, new: commit}); err != nil {
		return "", err
	}
	return commit, nil
}

func (g *git) commit(ctx context.Context, tree string, parents []string, message string) (string, error) {
	args := []string{"commit-tree", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	out, err := g.run(ctx, strings.NewReader(message), append(args, "-F", "-")...)
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(out)
	if !isSHA(sha) {
		return "", errors.New("git commit-tree returned no commit id")
	}
	return sha, nil
}

// isAncestor reports whether descendant is ancestor or has it in its history. Both commits
// must be in the clone.
func (f *Forge) isAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	_, err := f.git.run(ctx, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	switch {
	case err == nil:
		return true, nil
	case exitCode(err) == 1:
		return false, nil
	}
	return false, err
}

func (f *Forge) Contains(ctx context.Context, ancestor, descendant string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.git.ensure(ctx, ancestor, descendant); err != nil {
		return false, err
	}
	return f.isAncestor(ctx, ancestor, descendant)
}

func (f *Forge) FastForward(ctx context.Context, base, head string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	current, err := f.git.remoteHead(ctx, f.cfg.BaseBranch)
	if err != nil {
		return err
	}
	if current == head {
		return nil
	}
	if err := f.git.ensure(ctx, base, head); err != nil {
		return err
	}
	ff, err := f.isAncestor(ctx, base, head)
	if err != nil {
		return err
	}
	if !ff {
		return fmt.Errorf("%w: %s does not descend from %s", forge.ErrNotFastForward, head, base)
	}
	// CI is not skipped: the pipeline of the base branch deploys.
	return f.update(ctx, false, refUpdate{ref: "refs/heads/" + f.cfg.BaseBranch, old: base, new: head})
}

func (f *Forge) Tree(ctx context.Context, commit string) ([]forge.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.git.ensure(ctx, commit); err != nil {
		return nil, err
	}
	out, err := f.git.run(ctx, nil, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	var entries []forge.Entry
	for record := range strings.SplitSeq(out, "\x00") {
		if record == "" {
			continue
		}
		meta, path, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			return nil, forge.ErrIncomplete
		}
		entries = append(entries, forge.Entry{Path: path, Mode: fields[0], Type: fields[1], SHA: fields[2]})
	}
	return entries, nil
}

func validateBatch(key, base string, members []machine.Member, method forge.MergeMethod) error {
	if len(members) == 0 || len(key) < 16 || !isHex(key) || !isSHA(base) {
		return errors.New("a batch needs a hex key, a base and at least one member")
	}
	if method != forge.Merge && method != forge.Squash {
		return fmt.Errorf("unknown merge method %q", method)
	}
	return nil
}

func (f *Forge) BuildBatch(ctx context.Context, key, base string, members []machine.Member, method forge.MergeMethod) (machine.Build, error) {
	if err := validateBatch(key, base, members, method); err != nil {
		return machine.Build{}, err
	}
	return f.build(ctx, key, base, members, method, machine.BatchBranch(key), false)
}

func (f *Forge) BuildCandidate(ctx context.Context, key, base string, members []machine.Member, method forge.MergeMethod) (machine.Build, error) {
	if err := validateBatch(key, base, members, method); err != nil {
		return machine.Build{}, err
	}
	branch := tmpPrefix + key[:16]
	return f.build(ctx, key, base, members, method, branch, true)
}

// fetchMembers brings base and every member head into the clone.
func (f *Forge) fetchMembers(ctx context.Context, base string, members []machine.Member) error {
	shas := []string{base}
	for _, m := range members {
		shas = append(shas, m.Head)
	}
	err := f.git.ensure(ctx, shas...)
	if err == nil {
		return nil
	}
	// A server that refuses a fetch by id still advertises each merge request's head.
	args := []string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", f.git.url}
	for _, m := range members {
		args = append(args, fmt.Sprintf("+refs/merge-requests/%d/head:refs/mq/mr/%d", m.ID, m.ID))
	}
	if _, fetchErr := f.git.run(ctx, nil, args...); fetchErr != nil {
		return errors.Join(err, fetchErr)
	}
	return f.git.ensure(ctx, shas...)
}

// build makes one commit per member. Only the batch push starts CI.
func (f *Forge) build(ctx context.Context, key, base string, members []machine.Member, method forge.MergeMethod, branch string, skipCI bool) (machine.Build, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	current, err := f.git.remoteHead(ctx, branch)
	if err != nil {
		return machine.Build{}, err
	}
	if err := f.fetchMembers(ctx, base, members); err != nil {
		return machine.Build{}, err
	}
	info, err := f.git.run(ctx, nil, "show", "-s", "--date=raw", "--format=%T %cd", base)
	if err != nil {
		return machine.Build{}, err
	}
	tipTree, date, ok := strings.Cut(strings.TrimSpace(info), " ")
	if !ok || !isSHA(tipTree) {
		return machine.Build{}, errors.New("git returned no base tree or committer date")
	}
	// A retry in a fresh clone must produce the same commit IDs. Record
	// writes keep their own clock and nonce.
	g := *f.git
	g.env = append(slices.Clip(g.env), "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	var existing []string
	if current != "" {
		if err := g.ensure(ctx, current); err != nil {
			return machine.Build{}, err
		}
		chain, err := g.run(ctx, nil, "rev-list", "--first-parent", "-n", strconv.Itoa(len(members)), current)
		if err != nil {
			return machine.Build{}, err
		}
		existing = strings.Fields(chain)
		slices.Reverse(existing)
	}
	tip := base
	var commits []string
	for i, m := range members {
		if _, err := g.run(ctx, nil, "merge-base", base, m.Head); exitCode(err) == 1 {
			return machine.Build{Conflict: m.ID}, nil // unrelated histories
		} else if err != nil {
			return machine.Build{}, err
		}
		merged, err := g.run(ctx, nil, "merge-tree", "--write-tree", "--no-messages", tip, m.Head)
		if exitCode(err) == 1 {
			return machine.Build{Conflict: m.ID}, nil
		}
		if err != nil {
			return machine.Build{}, fmt.Errorf("merge !%d: %w", m.ID, err)
		}
		tree, _, _ := strings.Cut(merged, "\n")
		parents := []string{tip}
		if method == forge.Merge {
			parents = append(parents, m.Head)
		} else if tree == tipTree {
			return machine.Build{AlreadyMerged: m.ID}, nil
		}
		// The head's subject is fixed by its SHA. An MR title can change between ticks.
		title, err := g.run(ctx, nil, "show", "-s", "--format=%s", m.Head)
		if err != nil {
			return machine.Build{}, fmt.Errorf("read !%d: %w", m.ID, err)
		}
		author, coauthors, description, err := f.authorship(ctx, m.ID, base, m.Head)
		if err != nil {
			return machine.Build{}, fmt.Errorf("resolve author of !%d: %w", m.ID, err)
		}
		memberGit := g
		memberGit.env = append(slices.Clip(g.env), "GIT_AUTHOR_NAME="+author.name, "GIT_AUTHOR_EMAIL="+author.email)
		subjectAndKey := mergeMessage(m.ID, title, key)
		var sha string
		if len(existing) == len(members) {
			match, err := memberGit.matchesCommit(ctx, existing[i], tree, parents, subjectAndKey, author, coauthors)
			if err != nil {
				return machine.Build{}, err
			}
			if match {
				sha = existing[i]
			}
		}
		if sha == "" {
			message := addCoauthors(subjectAndKey, description, author, coauthors) + "\n"
			sha, err = memberGit.commit(ctx, tree, parents, message)
			if err != nil {
				return machine.Build{}, err
			}
		}
		tip, tipTree = sha, tree
		commits = append(commits, sha)
	}
	if current != tip {
		if err := f.update(ctx, skipCI, refUpdate{ref: "refs/heads/" + branch, old: current, new: tip}); err != nil {
			return machine.Build{}, err
		}
	}
	return machine.Build{Head: tip, Commits: commits}, nil
}

// matchesCommit validates the raw object, including headers and the pinned
// subject and key. The original description may have supplied different trailers.
func (g *git) matchesCommit(ctx context.Context, sha, tree string, parents []string, subjectAndKey string, owner commitAuthor, authors []commitAuthor) (bool, error) {
	author, err := g.run(ctx, nil, "var", "GIT_AUTHOR_IDENT")
	if err != nil {
		return false, err
	}
	committer, err := g.run(ctx, nil, "var", "GIT_COMMITTER_IDENT")
	if err != nil {
		return false, err
	}
	raw, err := g.run(ctx, nil, "cat-file", "commit", sha)
	if err != nil {
		return false, err
	}
	headers := "tree " + tree + "\nparent " + strings.Join(parents, "\nparent ") + "\nauthor " + author + "committer " + committer + "\n"
	trailers, ok := strings.CutPrefix(raw, headers+subjectAndKey+"\n")
	if !ok {
		return false, nil
	}
	// Only accept trailers the builder can emit, including all pinned authors.
	// Undo the mention escape before passing names through commitTitle again.
	description := strings.ReplaceAll(trailers, "@"+wordJoiner, "@")
	return raw == headers+addCoauthors(subjectAndKey, description, owner, authors)+"\n", nil
}

// mergeMessage is the message of a member's merge commit. Every one carries the key, so a
// build under a new key never reproduces an earlier build's commits, and results keyed on a
// commit cannot carry over.
func mergeMessage(iid int, title, key string) string {
	return "Merge !" + strconv.Itoa(iid) + ": " + commitTitle(title) + "\n\n" + keyTrailer + key
}

var (
	// skipDirective is what makes GitLab skip the pipeline of a commit.
	skipDirective = regexp.MustCompile(`(?i)\[(ci[ _-]skip|skip[ _-]ci)\]`)
	// closingKeyword is a word of GitLab's default issue_closing_pattern with what has to
	// follow it for a reference to be closed or a Jira issue transitioned.
	closingKeyword = regexp.MustCompile(`(?i)\b(clos(?:e[sd]?|ing)|fix(?:e[sd]|ing)?|resolv(?:e[sd]?|ing)|implement(?:s|ed|ing)?)(:?\s)`)
)

// wordJoiner is invisible and is not white space: it breaks a pattern without changing how
// the title reads.
const wordJoiner = "\u2060"

// commitTitle makes a subject safe to put on the base branch: one line that cannot skip
// the pipeline, close an issue or mention anyone.
func commitTitle(title string) string {
	for {
		// White space first: a tab or newline inside a directive becomes the space that
		// GitLab matches. Removing one directive can join the text around it into another.
		next := skipDirective.ReplaceAllString(strings.Join(strings.Fields(title), " "), "")
		if next == title {
			break
		}
		title = next
	}
	title = closingKeyword.ReplaceAllString(title, "${1}"+wordJoiner+"${2}")
	return strings.ReplaceAll(title, "@", "@"+wordJoiner)
}

// DeleteBranches deletes the batch and scratch branches this adapter created, other than
// keep.
func (f *Forge) DeleteBranches(ctx context.Context, keep string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	keep = "refs/heads/" + strings.TrimPrefix(keep, "refs/heads/")
	list := func() (map[string]string, error) {
		return f.git.remoteRefs(ctx, "refs/heads/"+batchPrefix+"*", "refs/heads/"+tmpPrefix+"*")
	}
	refs, err := list()
	if err != nil {
		return err
	}
	var updates []refUpdate
	for ref, sha := range refs {
		if ref != keep && ownedBranch.MatchString(ref) {
			updates = append(updates, refUpdate{ref: ref, old: sha})
		}
	}
	if len(updates) == 0 {
		return nil
	}
	slices.SortFunc(updates, func(a, b refUpdate) int { return strings.Compare(a.ref, b.ref) })
	cleanup, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	pushErr := f.git.push(cleanup, true, updates...)
	if pushErr == nil {
		return nil
	}
	// One already deleted by someone else is not a failure.
	refs, err = list()
	if err != nil {
		return errors.Join(pushErr, err)
	}
	var errs []error
	for _, u := range updates {
		if refs[u.ref] != u.old {
			continue
		}
		// GitLab deletes a protected branch through the API only, never by a push.
		branch := strings.TrimPrefix(u.ref, "refs/heads/")
		_, err := f.api.Branches.DeleteBranch(f.cfg.Project, branch, sdk.WithContext(cleanup))
		if errors.Is(err, sdk.ErrNotFound) {
			continue // already gone
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("delete %s: %w", u.ref, errors.Join(pushErr, err)))
		}
	}
	return errors.Join(errs...)
}
