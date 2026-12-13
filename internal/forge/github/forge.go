package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/millstonehq/mergequeue/internal/core"
	"github.com/millstonehq/mergequeue/internal/forge"
)

type ForgeConfig struct {
	Config
	BaseBranch     string
	Label          string
	RequiredChecks []string
}

type Forge struct {
	api *Client
	cfg ForgeConfig
}

var _ forge.Forge = (*Forge)(nil)

func New(cfg ForgeConfig) (*Forge, error) {
	api, err := NewClient(cfg.Config)
	if err != nil {
		return nil, err
	}
	if cfg.BaseBranch == "" || cfg.Label == "" {
		return nil, fmt.Errorf("base branch and queue label are required")
	}
	return &Forge{api: api, cfg: cfg}, nil
}

type label struct {
	Name string `json:"name"`
}

type pull struct {
	Number int     `json:"number"`
	Title  string  `json:"title"`
	Body   string  `json:"body"`
	Labels []label `json:"labels"`
	Head   struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

func list[T any](ctx context.Context, api *Client, path string) ([]T, error) {
	var all []T
	err := api.Pages(ctx, path, func(raw json.RawMessage) (bool, error) {
		var page []T
		if err := json.Unmarshal(raw, &page); err != nil {
			return false, err
		}
		all = append(all, page...)
		return true, nil
	})
	return all, err
}

func (f *Forge) Changes(ctx context.Context) ([]core.Change, error) {
	pulls, err := list[pull](ctx, f.api, "/pulls?state=open&per_page=100&base="+url.QueryEscape(f.cfg.BaseBranch))
	if err != nil {
		return nil, err
	}
	var changes []core.Change
	for _, pr := range pulls {
		if !hasLabel(pr.Labels, f.cfg.Label) {
			continue
		}
		labelledAt, err := f.labelledAt(ctx, pr.Number)
		if err != nil {
			return nil, err
		}
		ready, err := f.ready(ctx, pr.Head.SHA)
		if err != nil {
			return nil, err
		}
		changes = append(changes, core.Change{ID: pr.Number, Head: pr.Head.SHA, LabelledAt: labelledAt, Ready: ready})
	}
	return changes, nil
}

func hasLabel(labels []label, name string) bool {
	for _, l := range labels {
		if l.Name == name {
			return true
		}
	}
	return false
}

func (f *Forge) labelledAt(ctx context.Context, id int) (time.Time, error) {
	type event struct {
		Event     string    `json:"event"`
		Label     label     `json:"label"`
		CreatedAt time.Time `json:"created_at"`
	}
	events, err := list[event](ctx, f.api, fmt.Sprintf("/issues/%d/timeline?per_page=100", id))
	if err != nil {
		return time.Time{}, err
	}
	var latest time.Time
	for _, event := range events {
		if event.Event == "labeled" && event.Label.Name == f.cfg.Label && event.CreatedAt.After(latest) {
			latest = event.CreatedAt
		}
	}
	if latest.IsZero() {
		return latest, fmt.Errorf("PR #%d has no timeline event for label %q", id, f.cfg.Label)
	}
	return latest, nil
}

func (f *Forge) ready(ctx context.Context, head string) (bool, error) {
	if len(f.cfg.RequiredChecks) == 0 {
		return true, nil
	}
	type check struct {
		ID         int64  `json:"id"`
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	}
	observed := make(map[string]bool)
	record := func(name string, passed bool) {
		prior, exists := observed[name]
		observed[name] = passed && (!exists || prior)
	}
	// The newest check run of a name decides it, as in GitHub's required checks: a rerun that
	// passes replaces the failure before it. A skipped run passes, as it does there.
	newest := make(map[string]check)
	prefix := "/commits/" + url.PathEscape(head)
	if err := f.api.Pages(ctx, prefix+"/check-runs?filter=latest&per_page=100", func(raw json.RawMessage) (bool, error) {
		var page struct {
			Checks []check `json:"check_runs"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return false, err
		}
		for _, c := range page.Checks {
			if prior, seen := newest[c.Name]; !seen || c.ID > prior.ID {
				newest[c.Name] = c
			}
		}
		return true, nil
	}); err != nil {
		return false, err
	}
	for name, c := range newest {
		record(name, c.Status == "completed" && (c.Conclusion == "success" || c.Conclusion == "skipped"))
	}
	type status struct {
		Context string `json:"context"`
		State   string `json:"state"`
	}
	statuses, err := list[status](ctx, f.api, prefix+"/statuses?per_page=100")
	if err != nil {
		return false, err
	}
	// GitHub returns statuses newest first.
	seen := make(map[string]bool)
	for _, s := range statuses {
		if !seen[s.Context] {
			record(s.Context, s.State == "success")
			seen[s.Context] = true
		}
	}
	for _, name := range f.cfg.RequiredChecks {
		if !observed[name] {
			return false, nil
		}
	}
	return true, nil
}

type changedFile struct {
	Name     string `json:"filename"`
	Previous string `json:"previous_filename"`
}

func filePaths(files []changedFile) []string {
	var paths []string
	for _, file := range files {
		paths = append(paths, file.Name)
		if file.Previous != "" {
			paths = append(paths, file.Previous)
		}
	}
	return paths
}

func (f *Forge) BaseHead(ctx context.Context) (string, error) {
	return f.branchHead(ctx, f.cfg.BaseBranch)
}

func (f *Forge) ChangedPaths(ctx context.Context, from, to string) ([]string, error) {
	if from == to {
		return nil, nil
	}
	var comparison struct {
		Status string        `json:"status"`
		Files  []changedFile `json:"files"`
	}
	_, err := f.api.Request(ctx, http.MethodGet, "/compare/"+url.PathEscape(from)+"..."+url.PathEscape(to)+"?per_page=1", nil, &comparison)
	if err != nil {
		return nil, err
	}
	if len(comparison.Files) >= 300 || (comparison.Status != "ahead" && comparison.Status != "identical") {
		return f.compareTrees(ctx, from, to)
	}
	return filePaths(comparison.Files), nil
}

func (f *Forge) Merge(ctx context.Context, id int, head string) (bool, string, error) {
	var result struct {
		Merged  bool   `json:"merged"`
		Message string `json:"message"`
	}
	status, err := f.api.pushRequest(ctx, http.MethodPut, fmt.Sprintf("/pulls/%d/merge", id), map[string]string{"sha": head, "merge_method": "squash"}, &result)
	switch status {
	case http.StatusMethodNotAllowed, http.StatusConflict, http.StatusUnprocessableEntity:
		var response *APIError
		if !errors.As(err, &response) {
			return false, "", err
		}
		if json.Unmarshal([]byte(response.Message), &result) == nil && result.Message != "" {
			return false, result.Message, nil
		}
		return false, http.StatusText(status), nil
	}
	if err != nil || result.Merged {
		return result.Merged, "", err
	}
	return false, result.Message, nil
}

func (f *Forge) Merged(ctx context.Context, id int) (bool, error) {
	status, err := f.api.Request(ctx, http.MethodGet, fmt.Sprintf("/pulls/%d/merge", id), nil, nil)
	if status == http.StatusNotFound {
		return false, nil
	}
	return status == http.StatusNoContent, err
}

func (f *Forge) Eject(ctx context.Context, id int, comment string) error {
	status, err := f.api.Request(ctx, http.MethodDelete, fmt.Sprintf("/issues/%d/labels/%s", id, url.PathEscape(f.cfg.Label)), nil, nil)
	if status == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.api.Request(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/comments", id), map[string]string{"body": comment}, nil)
	return err
}

func (f *Forge) FileIssue(ctx context.Context, title, body string, labels []string) error {
	found := false
	err := f.api.Pages(ctx, "/issues?state=open&per_page=100", func(raw json.RawMessage) (bool, error) {
		var issues []struct {
			Number int             `json:"number"`
			Title  string          `json:"title"`
			Body   string          `json:"body"`
			Pull   json.RawMessage `json:"pull_request"`
		}
		if err := json.Unmarshal(raw, &issues); err != nil {
			return false, err
		}
		for _, issue := range issues {
			if issue.Title == title && len(issue.Pull) == 0 {
				found = true
				if issue.Body == body {
					return false, nil
				}
				return false, f.commentOnce(ctx, issue.Number, body)
			}
		}
		return true, nil
	})
	if err != nil || found {
		return err
	}
	issue := map[string]any{"title": title, "body": body}
	// GitHub refuses "labels": null with 422.
	if len(labels) > 0 {
		issue["labels"] = labels
	}
	_, err = f.api.Request(ctx, http.MethodPost, "/issues", issue, nil)
	return err
}

func (f *Forge) commentOnce(ctx context.Context, id int, body string) error {
	type comment struct {
		Body string `json:"body"`
	}
	path := fmt.Sprintf("/issues/%d/comments", id)
	existing, err := list[comment](ctx, f.api, path+"?per_page=100")
	if err != nil {
		return err
	}
	for _, c := range existing {
		if strings.ReplaceAll(c.Body, "\r\n", "\n") == strings.ReplaceAll(body, "\r\n", "\n") {
			return nil
		}
	}
	_, err = f.api.Request(ctx, http.MethodPost, path, comment{Body: body}, nil)
	return err
}

type treeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
}

func (f *Forge) compareTrees(ctx context.Context, from, to string) ([]string, error) {
	before, err := f.readCommit(ctx, from)
	if err != nil {
		return nil, err
	}
	after, err := f.readCommit(ctx, to)
	if err != nil {
		return nil, err
	}
	var changed []string
	err = f.treeDiff(ctx, "", before.Tree.SHA, after.Tree.SHA, &changed)
	slices.Sort(changed)
	return slices.Compact(changed), err
}

// treeDiff skips unchanged subtrees and asks for each changed directory separately.
func (f *Forge) treeDiff(ctx context.Context, prefix, before, after string, changed *[]string) error {
	if before == after {
		return nil
	}
	old, err := f.tree(ctx, before)
	if err != nil {
		return err
	}
	current, err := f.tree(ctx, after)
	if err != nil {
		return err
	}
	for name, entry := range old {
		if _, ok := current[name]; !ok {
			if err := f.entryDiff(ctx, prefix+name, entry, treeEntry{}, changed); err != nil {
				return err
			}
		}
	}
	for name, entry := range current {
		if err := f.entryDiff(ctx, prefix+name, old[name], entry, changed); err != nil {
			return err
		}
	}
	return nil
}

func (f *Forge) entryDiff(ctx context.Context, name string, before, after treeEntry, changed *[]string) error {
	var beforeTree, afterTree string
	if before.Type == "tree" {
		beforeTree = before.SHA
		before = treeEntry{}
	}
	if after.Type == "tree" {
		afterTree = after.SHA
		after = treeEntry{}
	}
	if before != after {
		*changed = append(*changed, name)
	}
	return f.treeDiff(ctx, name+"/", beforeTree, afterTree, changed)
}

func (f *Forge) tree(ctx context.Context, sha string) (map[string]treeEntry, error) {
	if sha == "" {
		return nil, nil
	}
	var tree struct {
		Entries   []treeEntry `json:"tree"`
		Truncated bool        `json:"truncated"`
	}
	if _, err := f.api.Request(ctx, http.MethodGet, "/git/trees/"+url.PathEscape(sha), nil, &tree); err != nil {
		return nil, err
	}
	if tree.Truncated {
		return nil, fmt.Errorf("GitHub returned a truncated git tree")
	}
	entries := make(map[string]treeEntry, len(tree.Entries))
	for _, entry := range tree.Entries {
		entries[entry.Path] = entry
	}
	return entries, nil
}
