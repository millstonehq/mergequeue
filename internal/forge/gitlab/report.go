package gitlab

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/gitlabapi"
)

// statusName is the commit status the queue sets on every labeled merge request's head.
const statusName = "merge queue"

var gitlabState = map[forge.StatusState]string{
	forge.StatusPending: "pending", forge.StatusSuccess: "success", forge.StatusFailure: "failed",
}

func (f *Forge) SetStatus(ctx context.Context, sha string, s forge.Status) error {
	state, ok := gitlabState[s.State]
	if !ok || !isSHA(sha) {
		return errors.New("a status needs a commit id and a known state")
	}
	body := map[string]string{"state": state, "name": statusName}
	if s.Description != "" {
		body["description"] = gitlabapi.Truncate(s.Description, 140)
	}
	if s.URL != "" {
		body["target_url"] = s.URL
	}
	// Without a pipeline to join, GitLab makes one for the status. It becomes the MR's head
	// pipeline and hides the required jobs, so no status is posted then.
	f.headsMu.Lock()
	p, ok := f.pipelines[sha]
	f.headsMu.Unlock()
	if !ok {
		return nil
	}
	body["pipeline_id"], body["ref"] = strconv.Itoa(p.ID), p.Ref
	_, err := f.api.Do(ctx, http.MethodPost, "/statuses/"+sha, nil, body, nil)
	// GitLab refuses to repeat a state: the status already is what was asked.
	var e *gitlabapi.Error
	if errors.As(err, &e) && e.Status == http.StatusBadRequest && strings.Contains(e.Body, "Cannot transition status") {
		return nil
	}
	return err
}

var quickAction = regexp.MustCompile(`(?m)^([ \t]*)/`)

// inert escapes lines GitLab would run as quick actions. Reasons quote test names, which the
// change under test chooses, and the queue's account can approve and merge.
func inert(body string) string {
	body = strings.ReplaceAll(body, "\r", "\n")
	return quickAction.ReplaceAllString(body, `${1}\/`)
}

func (f *Forge) Comment(ctx context.Context, id int, marker, body string) error {
	if marker != "" {
		type note struct {
			Body string `json:"body"`
		}
		notes, err := gitlabapi.All[note](ctx, f.api, mrPath(id)+"/notes", nil)
		if err != nil {
			return err
		}
		for _, n := range notes {
			if strings.Contains(n.Body, marker) {
				return nil
			}
		}
	}
	_, err := f.api.Do(ctx, http.MethodPost, mrPath(id)+"/notes", nil, map[string]string{"body": inert(body)}, nil)
	return err
}

// RemoveLabel does nothing unless the head is still the one Changes last listed: a push since
// then is untested and keeps its label. GitLab offers no conditional update, so a push
// between the read and the write still loses the label.
func (f *Forge) RemoveLabel(ctx context.Context, id int) error {
	f.headsMu.Lock()
	head, listed := f.heads[id]
	f.headsMu.Unlock()
	if !listed {
		return nil
	}
	mr, err := f.mergeRequest(ctx, id)
	if err != nil || mr.SHA != head {
		return err
	}
	_, err = f.api.Do(ctx, http.MethodPut, mrPath(id), nil, map[string]string{"remove_labels": f.cfg.Label}, nil)
	return err
}

func (f *Forge) Close(ctx context.Context, id int) error {
	_, err := f.api.Do(ctx, http.MethodPut, mrPath(id), nil, map[string]string{"state_event": "close"}, nil)
	return err
}

func (f *Forge) UpsertIssue(ctx context.Context, title, body string, open bool) error {
	type issue struct {
		IID         int    `json:"iid"`
		Title       string `json:"title"`
		Description string `json:"description"`
	}
	issues, err := gitlabapi.All[issue](ctx, f.api, "/issues", url.Values{"state": {"opened"}, "search": {title}, "in": {"title"}})
	if err != nil {
		return err
	}
	body = inert(body)
	for _, i := range issues {
		if i.Title != title {
			continue
		}
		update := map[string]string{}
		switch {
		case !open:
			update["state_event"] = "close"
		case i.Description != body:
			update["description"] = body
		default:
			return nil
		}
		_, err := f.api.Do(ctx, http.MethodPut, "/issues/"+strconv.Itoa(i.IID), nil, update, nil)
		return err
	}
	if !open {
		return nil
	}
	_, err = f.api.Do(ctx, http.MethodPost, "/issues", nil, map[string]string{"title": title, "description": body}, nil)
	return err
}
