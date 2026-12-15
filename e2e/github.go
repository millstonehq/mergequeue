package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	gh "github.com/google/go-github/v93/github"
)

// repo is the sandbox repository, reached with the driver's token.
type repo struct {
	api         *gh.Client
	owner, name string
	log         io.Writer
}

func newRepo(fullName, token string, log io.Writer) (*repo, error) {
	owner, name, ok := strings.Cut(fullName, "/")
	if !ok {
		return nil, fmt.Errorf("repository must be owner/name")
	}
	// The sandbox tree carries the mq binary as one blob, so uploads need a long timeout.
	api, err := gh.NewClient(gh.WithHTTPClient(&http.Client{Timeout: 5 * time.Minute}), gh.WithAuthToken(token))
	if err != nil {
		return nil, err
	}
	return &repo{api: api, owner: owner, name: name, log: log}, nil
}

func (r *repo) logf(format string, args ...any) {
	fmt.Fprintf(r.log, "%s %s\n", time.Now().UTC().Format("15:04:05"), fmt.Sprintf(format, args...))
}

func statusOf(resp *gh.Response) int {
	if resp == nil || resp.Response == nil {
		return 0
	}
	return resp.StatusCode
}

// preflight fails early, with the setting to fix, when the sandbox lacks a secret its
// workflows read. A token that may not list secrets skips the check.
func (r *repo) preflight(ctx context.Context, secrets secretNames) error {
	if _, resp, err := r.api.Repositories.Get(ctx, r.owner, r.name); err != nil {
		if statusOf(resp) == http.StatusNotFound {
			return fmt.Errorf("%s/%s does not exist, or the token cannot read it", r.owner, r.name)
		}
		return err
	}
	present := map[string]bool{}
	listed := false
	for _, list := range []func(context.Context, string, string, *gh.ListOptions) (*gh.Secrets, *gh.Response, error){
		r.api.Actions.ListRepoSecrets, r.api.Actions.ListRepoOrgSecrets,
	} {
		opts := &gh.ListOptions{PerPage: 100}
		for {
			page, resp, err := list(ctx, r.owner, r.name, opts)
			if err != nil {
				break
			}
			listed = true
			for _, s := range page.Secrets {
				present[s.Name] = true
			}
			if resp.NextPage == 0 {
				break
			}
			opts.Page = resp.NextPage
		}
	}
	if !listed {
		r.logf("the token cannot list the sandbox's secrets; skipping the secret check")
		return nil
	}
	var missing []string
	for _, name := range []string{secrets.AppID, secrets.AppKey, secrets.S3KeyID, secrets.S3SecretKey} {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s/%s has no Actions secret named %s", r.owner, r.name, strings.Join(missing, ", "))
	}
	return nil
}

// reset makes main a new root commit holding tree and removes everything an earlier run left:
// runs in flight, open pull requests, the queue's issue and every other branch.
func (r *repo) reset(ctx context.Context, tree map[string]file) (string, error) {
	r.logf("reset: cancelling workflow runs in flight")
	if err := r.cancelRuns(ctx); err != nil {
		return "", err
	}
	r.logf("reset: closing open pull requests and the %q issue", issueTitle)
	for pr, err := range r.api.PullRequests.ListIter(ctx, r.owner, r.name, &gh.PullRequestListOptions{State: "open"}) {
		if err != nil {
			return "", err
		}
		if _, _, err := r.api.PullRequests.Edit(ctx, r.owner, r.name, pr.GetNumber(), &gh.PullRequest{State: gh.Ptr("closed")}); err != nil {
			return "", fmt.Errorf("close #%d: %w", pr.GetNumber(), err)
		}
	}
	for issue, err := range r.api.Issues.ListByRepoIter(ctx, r.owner, r.name, &gh.IssueListByRepoOptions{State: "open"}) {
		if err != nil {
			return "", err
		}
		if issue.IsPullRequest() || issue.GetTitle() != issueTitle {
			continue
		}
		if _, _, err := r.api.Issues.Update(ctx, r.owner, r.name, issue.GetNumber(), gh.UpdateIssueRequest{State: gh.Ptr("closed")}); err != nil {
			return "", fmt.Errorf("close issue #%d: %w", issue.GetNumber(), err)
		}
	}

	r.logf("reset: writing the sandbox tree as a new root commit on %s", sandboxBase)
	root, err := r.rootCommit(ctx, tree)
	if err != nil {
		return "", err
	}
	if err := r.setBranch(ctx, sandboxBase, root); err != nil {
		return "", err
	}
	repository, _, err := r.api.Repositories.Get(ctx, r.owner, r.name)
	if err != nil {
		return "", err
	}
	if repository.GetDefaultBranch() != sandboxBase {
		if _, _, err := r.api.Repositories.Edit(ctx, r.owner, r.name, &gh.Repository{DefaultBranch: gh.Ptr(sandboxBase)}); err != nil {
			return "", fmt.Errorf("make %s the default branch: %w", sandboxBase, err)
		}
	}

	r.logf("reset: deleting every branch but %s", sandboxBase)
	var others []string
	for branch, err := range r.api.Repositories.ListBranchesIter(ctx, r.owner, r.name, nil) {
		if err != nil {
			return "", err
		}
		if branch.GetName() != sandboxBase {
			others = append(others, branch.GetName())
		}
	}
	for _, branch := range others {
		resp, err := r.api.Git.DeleteRef(ctx, r.owner, r.name, "heads/"+branch)
		if err != nil && statusOf(resp) != http.StatusNotFound && statusOf(resp) != http.StatusUnprocessableEntity {
			return "", fmt.Errorf("delete %s: %w", branch, err)
		}
	}

	_, resp, err := r.api.Issues.CreateLabel(ctx, r.owner, r.name, gh.CreateIssueLabelRequest{Name: sandboxLabel, Color: gh.Ptr("0e8a16")})
	if err != nil && statusOf(resp) != http.StatusUnprocessableEntity { // 422: it exists
		return "", fmt.Errorf("create the %q label: %w", sandboxLabel, err)
	}
	return root, nil
}

// activeRuns lists the repository's runs that have not completed.
func (r *repo) activeRuns(ctx context.Context) ([]*gh.WorkflowRun, error) {
	var active []*gh.WorkflowRun
	for _, status := range []string{"queued", "in_progress", "waiting", "pending", "requested"} {
		runs, _, err := r.api.Actions.ListRepositoryWorkflowRuns(ctx, r.owner, r.name, &gh.ListWorkflowRunsOptions{Status: status, ListOptions: gh.ListOptions{PerPage: 100}})
		if err != nil {
			return nil, err
		}
		active = append(active, runs.WorkflowRuns...)
	}
	return active, nil
}

// cancelRuns cancels every run in flight and waits up to three minutes for them to stop.
func (r *repo) cancelRuns(ctx context.Context) error {
	deadline := time.Now().Add(3 * time.Minute)
	for {
		active, err := r.activeRuns(ctx)
		if err != nil {
			return err
		}
		if len(active) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			r.logf("reset: %d runs still in flight after cancelling; continuing", len(active))
			return nil
		}
		for _, run := range active {
			resp, err := r.api.Actions.CancelWorkflowRunByID(ctx, r.owner, r.name, run.GetID())
			if err != nil && statusOf(resp) != http.StatusConflict { // 409: already finishing
				r.logf("reset: cancel run %d: %v", run.GetID(), err)
			}
		}
		if err := sleep(ctx, 10*time.Second); err != nil {
			return err
		}
	}
}

// rootCommit writes tree as a commit with no parent.
func (r *repo) rootCommit(ctx context.Context, tree map[string]file) (string, error) {
	var entries []*gh.TreeEntry
	for _, p := range sortedPaths(tree) {
		f := tree[p]
		sha, err := r.blob(ctx, f.Content)
		if err != nil {
			return "", fmt.Errorf("blob %s: %w", p, err)
		}
		entries = append(entries, &gh.TreeEntry{Path: gh.Ptr(p), Mode: gh.Ptr(f.Mode), Type: gh.Ptr("blob"), SHA: gh.Ptr(sha)})
	}
	t, _, err := r.api.Git.CreateTree(ctx, r.owner, r.name, "", entries)
	if err != nil {
		return "", err
	}
	return r.commit(ctx, t.GetSHA(), nil, "e2e: the sandbox tree")
}

// blob stores content. The Git data API refuses every write to an empty repository, so the
// first blob of a new repository is preceded by a commit through the contents API.
func (r *repo) blob(ctx context.Context, content []byte) (string, error) {
	request := gh.Blob{Content: base64.StdEncoding.EncodeToString(content), Encoding: gh.Ptr("base64")}
	b, resp, err := r.api.Git.CreateBlob(ctx, r.owner, r.name, request)
	if statusOf(resp) == http.StatusConflict {
		r.logf("the repository is empty; creating %s with a first commit", sandboxBase)
		_, _, err = r.api.Repositories.CreateFile(ctx, r.owner, r.name, "README.md", &gh.RepositoryContentFileOptions{
			Message: gh.Ptr("e2e: initialize the repository"), Content: []byte("mq end-to-end sandbox\n"), Branch: gh.Ptr(sandboxBase),
		})
		if err != nil {
			return "", fmt.Errorf("initialize the empty repository: %w", err)
		}
		b, _, err = r.api.Git.CreateBlob(ctx, r.owner, r.name, request)
	}
	if err != nil {
		return "", err
	}
	return b.GetSHA(), nil
}

func (r *repo) commit(ctx context.Context, tree string, parents []string, message string) (string, error) {
	c := gh.Commit{Message: gh.Ptr(message), Tree: &gh.Tree{SHA: gh.Ptr(tree)}}
	for _, p := range parents {
		c.Parents = append(c.Parents, &gh.Commit{SHA: gh.Ptr(p)})
	}
	created, _, err := r.api.Git.CreateCommit(ctx, r.owner, r.name, c, nil)
	if err != nil {
		return "", err
	}
	return created.GetSHA(), nil
}

// setBranch points branch at sha, creating it or moving it with force.
func (r *repo) setBranch(ctx context.Context, branch, sha string) error {
	_, resp, err := r.api.Git.UpdateRef(ctx, r.owner, r.name, "heads/"+branch, gh.UpdateRef{SHA: sha, Force: gh.Ptr(true)})
	if err == nil {
		return nil
	}
	if statusOf(resp) != http.StatusUnprocessableEntity && statusOf(resp) != http.StatusNotFound {
		return err
	}
	_, _, err = r.api.Git.CreateRef(ctx, r.owner, r.name, gh.CreateRef{Ref: "refs/heads/" + branch, SHA: sha})
	return err
}

func (r *repo) head(ctx context.Context, branch string) (string, error) {
	ref, _, err := r.api.Git.GetRef(ctx, r.owner, r.name, "heads/"+branch)
	if err != nil {
		return "", err
	}
	return ref.GetObject().GetSHA(), nil
}

// change maps a path to its new content; nil deletes the path.
type change map[string]*string

// commitOn makes a commit on parent applying c.
func (r *repo) commitOn(ctx context.Context, parent, message string, c change) (string, error) {
	base, _, err := r.api.Git.GetCommit(ctx, r.owner, r.name, parent)
	if err != nil {
		return "", err
	}
	var entries []*gh.TreeEntry
	for p, content := range c {
		entry := &gh.TreeEntry{Path: gh.Ptr(p), Mode: gh.Ptr(modeFile), Type: gh.Ptr("blob")}
		if content != nil {
			entry.Content = content
		}
		entries = append(entries, entry)
	}
	t, _, err := r.api.Git.CreateTree(ctx, r.owner, r.name, base.GetTree().GetSHA(), entries)
	if err != nil {
		return "", err
	}
	return r.commit(ctx, t.GetSHA(), []string{parent}, message)
}

// pushMain commits c on main without force, as a person moving main would.
func (r *repo) pushMain(ctx context.Context, message string, c change) (string, error) {
	main, err := r.head(ctx, sandboxBase)
	if err != nil {
		return "", err
	}
	sha, err := r.commitOn(ctx, main, message, c)
	if err != nil {
		return "", err
	}
	_, _, err = r.api.Git.UpdateRef(ctx, r.owner, r.name, "heads/"+sandboxBase, gh.UpdateRef{SHA: sha, Force: gh.Ptr(false)})
	return sha, err
}

type pull struct {
	Number int
	Head   string
	Title  string
}

// treeFiles identifies the leaves in a commit, including their object types and modes.
func (r *repo) treeFiles(ctx context.Context, sha string) (map[string][3]string, error) {
	commit, _, err := r.api.Git.GetCommit(ctx, r.owner, r.name, sha)
	if err != nil {
		return nil, err
	}
	tree, _, err := r.api.Git.GetTree(ctx, r.owner, r.name, commit.GetTree().GetSHA(), true)
	if err != nil {
		return nil, err
	}
	if tree.GetTruncated() {
		return nil, fmt.Errorf("tree for %s was truncated", sha)
	}
	files := make(map[string][3]string)
	for _, entry := range tree.Entries {
		if entry.GetType() != "tree" {
			files[entry.GetPath()] = [3]string{entry.GetType(), entry.GetMode(), entry.GetSHA()}
		}
	}
	return files, nil
}

// openPR pushes branch with c on top of main and opens a pull request from it.
func (r *repo) openPR(ctx context.Context, branch, title string, c change) (pull, error) {
	main, err := r.head(ctx, sandboxBase)
	if err != nil {
		return pull{}, err
	}
	sha, err := r.commitOn(ctx, main, title, c)
	if err != nil {
		return pull{}, err
	}
	if err := r.setBranch(ctx, branch, sha); err != nil {
		return pull{}, err
	}
	pr, _, err := r.api.PullRequests.Create(ctx, r.owner, r.name, gh.CreatePullRequest{
		Title: gh.Ptr(title), Head: branch, Base: sandboxBase, Body: gh.Ptr("Opened by the mq end-to-end driver."),
	})
	if err != nil {
		return pull{}, fmt.Errorf("open %s: %w", branch, err)
	}
	r.logf("opened #%d %q at %s", pr.GetNumber(), title, sha[:12])
	return pull{Number: pr.GetNumber(), Head: sha, Title: title}, nil
}

// checkPassed reports whether the newest run of the PR workflow on sha succeeded. It returns an
// error when that run finished without succeeding. It reads workflow runs rather than check
// runs, so the driver's token needs no Checks permission.
func (r *repo) checkPassed(ctx context.Context, sha string) (bool, error) {
	runs, _, err := r.api.Actions.ListWorkflowRunsByFileName(ctx, r.owner, r.name, prWorkflow, &gh.ListWorkflowRunsOptions{HeadSHA: sha})
	if err != nil {
		return false, err
	}
	if len(runs.WorkflowRuns) == 0 {
		return false, nil
	}
	run := runs.WorkflowRuns[0] // newest first
	if run.GetStatus() != "completed" {
		return false, nil
	}
	if run.GetConclusion() != "success" {
		return false, fmt.Errorf("%s on %s concluded %s", prWorkflow, sha[:12], run.GetConclusion())
	}
	return true, nil
}

// permanent reports whether err is a GitHub refusal that retrying cannot change: a missing
// permission or a missing resource.
func permanent(err error) bool {
	var e *gh.ErrorResponse
	if !errors.As(err, &e) || e.Response == nil {
		return false
	}
	switch e.Response.StatusCode {
	case http.StatusUnauthorized, http.StatusNotFound:
		return true
	case http.StatusForbidden:
		// GitHub answers a rate limit with 403 too; that one passes.
		var rate *gh.RateLimitError
		var abuse *gh.AbuseRateLimitError
		return !errors.As(err, &rate) && !errors.As(err, &abuse) && e.Response.Header.Get("X-Ratelimit-Remaining") != "0"
	}
	return false
}

// ticksIdle reports whether no run of the tick workflow is queued or running.
func (r *repo) ticksIdle(ctx context.Context) (bool, error) {
	runs, _, err := r.api.Actions.ListWorkflowRunsByFileName(ctx, r.owner, r.name, tickWorkflow, &gh.ListWorkflowRunsOptions{ListOptions: gh.ListOptions{PerPage: 30}})
	if err != nil {
		return false, err
	}
	for _, run := range runs.WorkflowRuns {
		if run.GetStatus() != "completed" {
			return false, nil
		}
	}
	return true, nil
}

func (r *repo) addLabel(ctx context.Context, number int) error {
	_, _, err := r.api.Issues.AddLabelsToIssue(ctx, r.owner, r.name, number, []string{sandboxLabel})
	if err == nil {
		r.logf("labeled #%d", number)
	}
	return err
}

func (r *repo) dispatchTick(ctx context.Context) error {
	_, _, err := r.api.Actions.CreateWorkflowDispatchEventByFileName(ctx, r.owner, r.name, tickWorkflow, gh.CreateWorkflowDispatchEventRequest{Ref: sandboxBase})
	if err == nil {
		r.logf("dispatched %s", tickWorkflow)
	}
	return err
}

// exists reports whether path is a file at ref.
func (r *repo) exists(ctx context.Context, ref, path string) (bool, error) {
	f, _, resp, err := r.api.Repositories.GetContents(ctx, r.owner, r.name, path, &gh.RepositoryContentGetOptions{Ref: ref})
	if statusOf(resp) == http.StatusNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return f != nil, nil
}

func (r *repo) pr(ctx context.Context, number int) (*gh.PullRequest, error) {
	pr, _, err := r.api.PullRequests.Get(ctx, r.owner, r.name, number)
	return pr, err
}

func (r *repo) comments(ctx context.Context, number int) ([]string, error) {
	var bodies []string
	for c, err := range r.api.Issues.ListCommentsIter(ctx, r.owner, r.name, number, nil) {
		if err != nil {
			return nil, err
		}
		bodies = append(bodies, c.GetBody())
	}
	return bodies, nil
}

func (r *repo) labeled(ctx context.Context, number int) (bool, error) {
	labels, _, err := r.api.Issues.ListLabelsByIssue(ctx, r.owner, r.name, number, &gh.ListOptions{PerPage: 100})
	if err != nil {
		return false, err
	}
	for _, l := range labels {
		if l.GetName() == sandboxLabel {
			return true, nil
		}
	}
	return false, nil
}

// stateRecord holds the fields of mq's record.json that the scenarios read.
type recordMember struct {
	ID int `json:"id"`
}

// runView is one workflow run as the API returns it.
type runView = *gh.WorkflowRun

type stateRecord struct {
	Phase   string         `json:"phase"`
	Head    string         `json:"head"`
	Members []recordMember `json:"members"`
}

const stateBranch = "mq/state"

// record reads record.json at ref; ok is false while mq/state does not exist.
func (r *repo) record(ctx context.Context, ref string) (rec stateRecord, ok bool, err error) {
	f, _, resp, err := r.api.Repositories.GetContents(ctx, r.owner, r.name, "record.json", &gh.RepositoryContentGetOptions{Ref: ref})
	if statusOf(resp) == http.StatusNotFound {
		return rec, false, nil
	}
	if err != nil {
		return rec, false, err
	}
	content, err := f.GetContent()
	if err != nil {
		return rec, false, err
	}
	return rec, true, json.Unmarshal([]byte(content), &rec)
}

type stateCommit struct {
	SHA     string
	Message string
}

// stateLog returns the commits of mq/state, newest first, up to limit. Each message is the
// tick's phase and reason.
func (r *repo) stateLog(ctx context.Context, limit int) ([]stateCommit, error) {
	var out []stateCommit
	for c, err := range r.api.Repositories.ListCommitsIter(ctx, r.owner, r.name, &gh.CommitsListOptions{SHA: stateBranch}) {
		if err != nil {
			return out, err
		}
		out = append(out, stateCommit{SHA: c.GetSHA(), Message: c.GetCommit().GetMessage()})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// lastBatchHead is the head of the newest record on mq/state that names one.
func (r *repo) lastBatchHead(ctx context.Context) (string, error) {
	log, err := r.stateLog(ctx, 50)
	if err != nil {
		return "", err
	}
	for _, c := range log {
		rec, ok, err := r.record(ctx, c.SHA)
		if err != nil {
			return "", err
		}
		if ok && rec.Head != "" {
			return rec.Head, nil
		}
	}
	return "", errors.New("no record on mq/state names a batch head")
}

// ciRuns lists the runs of the CI workflow for sha.
func (r *repo) ciRuns(ctx context.Context, sha string) ([]*gh.WorkflowRun, error) {
	runs, _, err := r.api.Actions.ListRepositoryWorkflowRuns(ctx, r.owner, r.name, &gh.ListWorkflowRunsOptions{HeadSHA: sha, ListOptions: gh.ListOptions{PerPage: 100}})
	if err != nil {
		return nil, err
	}
	var out []*gh.WorkflowRun
	for _, run := range runs.WorkflowRuns {
		if run.GetName() == ciWorkflow && run.GetHeadSHA() == sha {
			out = append(out, run)
		}
	}
	return out, nil
}

// issueBody returns the body of the open queue issue, or "".
func (r *repo) issueBody(ctx context.Context) (string, error) {
	for issue, err := range r.api.Issues.ListByRepoIter(ctx, r.owner, r.name, &gh.IssueListByRepoOptions{State: "open"}) {
		if err != nil {
			return "", err
		}
		if !issue.IsPullRequest() && issue.GetTitle() == issueTitle {
			return issue.GetBody(), nil
		}
	}
	return "", nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
