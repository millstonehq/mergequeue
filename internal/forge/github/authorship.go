package github

import (
	"context"
	"fmt"
	"strings"

	gh "github.com/google/go-github/v93/github"
)

// queueIdentity asks the Git API to resolve the push credential's identity. This
// works for installation tokens as well as user tokens. The commit is never referenced.
func (f *Forge) queueIdentity(ctx context.Context, base *gh.Commit) (*gh.CommitAuthor, error) {
	c, _, err := f.push.Git.CreateCommit(ctx, f.owner, f.repo, gh.Commit{
		Message: gh.Ptr("Resolve merge queue identity"),
		Tree:    base.GetTree(),
		Parents: []*gh.Commit{{SHA: base.SHA}},
	}, nil)
	if err != nil {
		return nil, err
	}
	date := base.GetCommitter().GetDate()
	if c.GetAuthor().GetName() == "" || c.GetAuthor().GetEmail() == "" || date.IsZero() {
		return nil, fmt.Errorf("GitHub did not return the queue identity or base committer date")
	}
	return &gh.CommitAuthor{Name: c.Author.Name, Email: c.Author.Email, Date: &date}, nil
}

func (f *Forge) authorship(ctx context.Context, pr *gh.PullRequest, base, head string, date *gh.Timestamp) (*gh.CommitAuthor, []*gh.RepositoryCommit, error) {
	user := pr.GetUser()
	if user.GetID() == 0 || user.GetLogin() == "" {
		return nil, nil, fmt.Errorf("PR #%d has no author account", pr.GetNumber())
	}
	commits, err := f.memberCommits(ctx, pr, base, head)
	if err != nil {
		return nil, nil, err
	}
	profile, _, err := f.api.Users.Get(ctx, user.GetLogin())
	if err != nil {
		return nil, nil, err
	}
	name := profile.GetName()
	if name == "" {
		name = user.GetLogin()
	}
	email := fmt.Sprintf("%d+%s@users.noreply.github.com", user.GetID(), user.GetLogin())
	for _, c := range commits {
		rawEmail := c.GetCommit().GetAuthor().GetEmail()
		if c.GetAuthor().GetID() == user.GetID() && rawEmail != "" && strings.EqualFold(rawEmail, profile.GetEmail()) {
			email = rawEmail
			break
		}
	}
	return &gh.CommitAuthor{Name: gh.Ptr(name), Email: gh.Ptr(email), Date: date}, commits, nil
}

func (f *Forge) memberCommits(ctx context.Context, pr *gh.PullRequest, base, head string) ([]*gh.RepositoryCommit, error) {
	// The pull request endpoint is capped at 250 commits and follows the
	// live head. Compare the pinned revisions when its list cannot be used.
	if pr.GetHead().GetSHA() == head {
		commits, err := all(func(opts gh.ListOptions) ([]*gh.RepositoryCommit, *gh.Response, error) {
			return f.api.PullRequests.ListCommits(ctx, f.owner, f.repo, pr.GetNumber(), &opts)
		})
		if err != nil {
			return nil, err
		}
		if len(commits) > 0 && len(commits) < 250 && commits[len(commits)-1].GetSHA() == head {
			return commits, nil
		}
	}
	return all(func(opts gh.ListOptions) ([]*gh.RepositoryCommit, *gh.Response, error) {
		comparison, resp, err := f.api.Repositories.CompareCommits(ctx, f.owner, f.repo, base, head, &opts)
		if err != nil {
			return nil, resp, err
		}
		return comparison.Commits, resp, nil
	})
}

func addCoauthors(message string, prAuthor int64, author *gh.CommitAuthor, commits []*gh.RepositoryCommit) string {
	seen := map[string]bool{strings.ToLower(author.GetEmail()): true}
	accounts := map[int64]bool{prAuthor: true}
	for line := range strings.Lines(message) {
		if email := coauthorEmail(line); email != "" {
			seen[email] = true
		}
	}
	for _, c := range commits {
		id := c.GetAuthor().GetID()
		if id != 0 && seen[strings.ToLower(strings.TrimSpace(c.GetCommit().GetAuthor().GetEmail()))] {
			accounts[id] = true
		}
	}
	for _, c := range commits {
		id := c.GetAuthor().GetID()
		raw := c.GetCommit().GetAuthor()
		name, email := strings.TrimSpace(raw.GetName()), strings.TrimSpace(raw.GetEmail())
		key := strings.ToLower(email)
		if accounts[id] || seen[key] || name == "" || email == "" ||
			strings.ContainsAny(name, "<>\r\n\x00") || strings.ContainsAny(email, "<> \t\r\n\x00") {
			continue
		}
		message = withTrailer(message, fmt.Sprintf("Co-authored-by: %s <%s>", name, email))
		seen[key] = true
		if id != 0 {
			accounts[id] = true
		}
	}
	return message
}

func coauthorEmail(line string) string {
	token, value, ok := strings.Cut(strings.TrimSpace(line), ":")
	if !ok || !strings.EqualFold(token, "Co-authored-by") {
		return ""
	}
	start := strings.LastIndex(value, "<")
	if start < 0 || !strings.HasSuffix(value, ">") {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(value[start+1 : len(value)-1]))
}
