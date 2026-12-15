package github

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	gh "github.com/google/go-github/v93/github"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

// statusContext is the commit status the queue sets on every labeled PR's head.
const statusContext = "merge queue"

type ForgeConfig struct {
	Repository     string   // owner/name
	BaseBranch     string   // the branch the queue fast-forwards
	Label          string   // the queue label
	RequiredChecks []string // check runs or commit statuses a PR head needs before it is ready
	BaseURL        string   // REST API root; default https://api.github.com
	Token          string   // reads and reporting
	PushToken      string   // contents writes and ref updates; must be able to start workflows
	HTTPClient     *http.Client
}

type Forge struct {
	api         *gh.Client // forge token
	push        *gh.Client // push token
	owner, repo string
	cfg         ForgeConfig
}

var _ forge.Forge = (*Forge)(nil)

func New(cfg ForgeConfig) (*Forge, error) {
	owner, repo, ok := strings.Cut(cfg.Repository, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return nil, fmt.Errorf("repository must be owner/name")
	}
	if cfg.BaseBranch == "" || cfg.Label == "" {
		return nil, fmt.Errorf("base branch and queue label are required")
	}
	if cfg.Token == "" || cfg.PushToken == "" {
		return nil, fmt.Errorf("forge token and push token are required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.github.com"
	}
	if u, err := url.Parse(cfg.BaseURL); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("invalid GitHub API base URL")
	}
	api, err := newClient(cfg, cfg.Token)
	if err != nil {
		return nil, err
	}
	push, err := newClient(cfg, cfg.PushToken)
	if err != nil {
		return nil, err
	}
	return &Forge{api: api, push: push, owner: owner, repo: repo, cfg: cfg}, nil
}

func newClient(cfg ForgeConfig, token string) (*gh.Client, error) {
	base := http.DefaultTransport
	timeout := 30 * time.Second
	if cfg.HTTPClient != nil {
		if cfg.HTTPClient.Transport != nil {
			base = cfg.HTTPClient.Transport
		}
		if cfg.HTTPClient.Timeout != 0 {
			timeout = cfg.HTTPClient.Timeout
		}
	}
	return gh.NewClient(
		gh.WithHTTPClient(&http.Client{Timeout: timeout}),
		gh.WithTransport(&retrying{next: base, now: time.Now, sleep: sleep}),
		gh.WithAuthToken(token),
		gh.WithURLs(&cfg.BaseURL, nil),
		// retrying waits out rate limits; go-github's own check would refuse requests
		// locally instead.
		gh.WithDisableRateLimitCheck(),
	)
}

func status(resp *gh.Response) int {
	if resp == nil || resp.Response == nil {
		return 0
	}
	return resp.StatusCode
}

// refused reports whether err is a 422 whose message contains one of the phrases.
func refused(resp *gh.Response, err error, phrases ...string) bool {
	var e *gh.ErrorResponse
	if status(resp) != http.StatusUnprocessableEntity || !errors.As(err, &e) {
		return false
	}
	message := strings.ToLower(e.Message)
	for _, phrase := range phrases {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}

// all reads every page of a list.
func all[T any](fetch func(gh.ListOptions) ([]T, *gh.Response, error)) ([]T, error) {
	opts := gh.ListOptions{PerPage: 100}
	var out []T
	for {
		page, resp, err := fetch(opts)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if resp.NextPage == 0 {
			return out, nil
		}
		if resp.NextPage <= opts.Page {
			return nil, fmt.Errorf("GitHub pagination did not advance past page %d", opts.Page)
		}
		opts.Page = resp.NextPage
	}
}

// head returns a branch's commit, or "" when the branch does not exist.
func (f *Forge) head(ctx context.Context, branch string) (string, error) {
	ref, resp, err := f.api.Git.GetRef(ctx, f.owner, f.repo, "heads/"+branch)
	if status(resp) == http.StatusNotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if ref.GetObject().GetSHA() == "" {
		return "", fmt.Errorf("GitHub returned no commit for branch %s", branch)
	}
	return ref.GetObject().GetSHA(), nil
}

func (f *Forge) Main(ctx context.Context) (string, error) {
	sha, err := f.head(ctx, f.cfg.BaseBranch)
	if err == nil && sha == "" {
		err = fmt.Errorf("base branch %s does not exist", f.cfg.BaseBranch)
	}
	return sha, err
}

func (f *Forge) Changes(ctx context.Context) ([]forge.Change, error) {
	pulls, err := all(func(o gh.ListOptions) ([]*gh.PullRequest, *gh.Response, error) {
		return f.api.PullRequests.List(ctx, f.owner, f.repo, &gh.PullRequestListOptions{State: "open", Base: f.cfg.BaseBranch, ListOptions: o})
	})
	if err != nil {
		return nil, err
	}
	var changes []forge.Change
	for _, pr := range pulls {
		if !hasLabel(pr, f.cfg.Label) {
			continue
		}
		change := forge.Change{Change: machine.Change{ID: pr.GetNumber(), Head: pr.GetHead().GetSHA()}}
		at, err := f.labeledAt(ctx, change.ID)
		if err == nil {
			change.LabeledAt = at
			err = f.readChecks(ctx, &change)
		}
		if err != nil {
			change.Ready = false
			log.Printf("mq: PR #%d is not ready: %v", change.ID, err)
		}
		changes = append(changes, change)
	}
	return changes, nil
}

func hasLabel(pr *gh.PullRequest, label string) bool {
	for _, l := range pr.Labels {
		if l.GetName() == label {
			return true
		}
	}
	return false
}

// labeledAt is the time of the newest labeled event for the queue label.
func (f *Forge) labeledAt(ctx context.Context, id int) (time.Time, error) {
	events, err := all(func(o gh.ListOptions) ([]*gh.IssueEvent, *gh.Response, error) {
		return f.api.Issues.ListIssueEvents(ctx, f.owner, f.repo, id, &o)
	})
	if err != nil {
		return time.Time{}, err
	}
	var latest time.Time
	for _, e := range events {
		if e.GetEvent() == "labeled" && e.GetLabel().GetName() == f.cfg.Label && e.GetCreatedAt().After(latest) {
			latest = e.GetCreatedAt().Time
		}
	}
	if latest.IsZero() {
		return latest, fmt.Errorf("no labeled event for %q", f.cfg.Label)
	}
	return latest, nil
}

// readChecks records whether every required check passed and the first terminal failure. The newest check run of a
// name decides it, as in GitHub's required checks, and a skipped run passes. A name
// reported both as a check run and as a commit status must pass in both.
func (f *Forge) readChecks(ctx context.Context, change *forge.Change) error {
	if len(f.cfg.RequiredChecks) == 0 {
		change.Ready = true
		return nil
	}
	head := change.Head
	runs, err := all(func(o gh.ListOptions) ([]*gh.CheckRun, *gh.Response, error) {
		res, resp, err := f.api.Checks.ListCheckRunsForRef(ctx, f.owner, f.repo, head, &gh.ListCheckRunsOptions{Filter: gh.Ptr("latest"), ListOptions: o})
		return res.GetCheckRuns(), resp, err
	})
	if err != nil {
		return err
	}
	statuses, err := all(func(o gh.ListOptions) ([]*gh.RepoStatus, *gh.Response, error) {
		res, resp, err := f.api.Repositories.GetCombinedStatus(ctx, f.owner, f.repo, head, &o)
		return res.GetStatuses(), resp, err
	})
	if err != nil {
		return err
	}

	newest := map[string]*gh.CheckRun{}
	for _, run := range runs {
		if prior, seen := newest[run.GetName()]; !seen || run.GetID() > prior.GetID() {
			newest[run.GetName()] = run
		}
	}
	passed := map[string]bool{}
	observe := func(name string, ok bool) {
		prior, seen := passed[name]
		passed[name] = ok && (!seen || prior)
	}
	failed := map[string]string{}
	for name, run := range newest {
		completed := run.GetStatus() == "completed"
		conclusion := run.GetConclusion()
		ok := completed && (conclusion == "success" || conclusion == "skipped")
		observe(name, ok)
		if completed && !ok && conclusion != "" {
			failed[name] = conclusion
		}
	}
	// The combined status holds the newest status of each context.
	seen := map[string]bool{}
	for _, s := range statuses {
		if !seen[s.GetContext()] {
			seen[s.GetContext()] = true
			name, state := s.GetContext(), s.GetState()
			observe(name, state == "success")
			if (state == "failure" || state == "error") && failed[name] == "" {
				failed[name] = state
			}
			if name == statusContext {
				change.QueueStatus = forge.Status{State: forge.StatusState(state), Description: s.GetDescription(), URL: s.GetTargetURL()}
			}
		}
	}
	change.Ready = true
	for _, name := range f.cfg.RequiredChecks {
		change.Ready = change.Ready && passed[name]
		if conclusion := failed[name]; change.FailedCheck == "" && conclusion != "" {
			change.FailedCheck = truncate(name, 138-len(conclusion)) + ": " + conclusion
		}
	}
	return nil
}

func (f *Forge) SetStatus(ctx context.Context, sha string, s forge.Status) error {
	body := gh.RepoStatus{State: gh.Ptr(string(s.State)), Context: gh.Ptr(statusContext)}
	if s.Description != "" {
		body.Description = gh.Ptr(truncate(s.Description, 140))
	}
	if s.URL != "" {
		body.TargetURL = gh.Ptr(s.URL)
	}
	_, _, err := f.api.Repositories.CreateStatus(ctx, f.owner, f.repo, sha, body)
	return err
}

func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

func (f *Forge) Comment(ctx context.Context, id int, marker, body string) error {
	if marker != "" {
		comments, err := all(func(o gh.ListOptions) ([]*gh.IssueComment, *gh.Response, error) {
			return f.api.Issues.ListComments(ctx, f.owner, f.repo, id, &gh.IssueListCommentsOptions{ListOptions: o})
		})
		if err != nil {
			return err
		}
		for _, c := range comments {
			if strings.Contains(c.GetBody(), marker) {
				return nil
			}
		}
	}
	_, _, err := f.api.Issues.CreateComment(ctx, f.owner, f.repo, id, gh.IssueCommentRequest{Body: body})
	return err
}

func (f *Forge) RemoveLabel(ctx context.Context, id int) error {
	resp, err := f.api.Issues.RemoveLabelForIssue(ctx, f.owner, f.repo, id, f.cfg.Label)
	if status(resp) == http.StatusNotFound {
		return nil
	}
	return err
}

func (f *Forge) Close(ctx context.Context, id int) error {
	_, _, err := f.api.PullRequests.Edit(ctx, f.owner, f.repo, id, &gh.PullRequest{State: gh.Ptr("closed")})
	return err
}

func (f *Forge) UpsertIssue(ctx context.Context, title, body string, open bool) error {
	issues, err := all(func(o gh.ListOptions) ([]*gh.Issue, *gh.Response, error) {
		return f.api.Issues.ListByRepo(ctx, f.owner, f.repo, &gh.IssueListByRepoOptions{State: "open", ListOptions: o})
	})
	if err != nil {
		return err
	}
	for _, issue := range issues {
		if issue.IsPullRequest() || issue.GetTitle() != title {
			continue
		}
		var update gh.UpdateIssueRequest
		switch {
		case !open:
			update.State = gh.Ptr("closed")
		case issue.GetBody() != body:
			update.Body = gh.Ptr(body)
		default:
			return nil
		}
		_, _, err := f.api.Issues.Update(ctx, f.owner, f.repo, issue.GetNumber(), update)
		return err
	}
	if !open {
		return nil
	}
	_, _, err = f.api.Issues.Create(ctx, f.owner, f.repo, gh.CreateIssueRequest{Title: title, Body: gh.Ptr(body)})
	return err
}
