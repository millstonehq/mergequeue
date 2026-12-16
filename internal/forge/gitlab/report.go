package gitlab

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/gitlabclient"
	sdk "gitlab.com/gitlab-org/api/client-go"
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
	body := &sdk.SetCommitStatusOptions{State: sdk.BuildStateValue(state), Name: sdk.Ptr(statusName)}
	if s.Description != "" {
		description := []rune(s.Description)
		body.Description = sdk.Ptr(string(description[:min(140, len(description))]))
	}
	if s.URL != "" {
		body.TargetURL = &s.URL
	}
	// Without a pipeline to join, GitLab makes one for the status. It becomes the MR's head
	// pipeline and hides the required jobs, so no status is posted then. A head that is no
	// longer on an open merge request, such as one just merged, joins its newest merge
	// request pipeline.
	f.headsMu.Lock()
	p, ok := f.pipelines[sha]
	f.headsMu.Unlock()
	id, ref := p.ID, p.Ref
	if !ok {
		found, _, err := f.api.Pipelines.ListProjectPipelines(f.cfg.Project, &sdk.ListProjectPipelinesOptions{
			ListOptions: sdk.ListOptions{PerPage: 1}, SHA: &sha, Source: sdk.Ptr("merge_request_event"),
			OrderBy: sdk.Ptr("id"), Sort: sdk.Ptr("desc"),
		}, sdk.WithContext(ctx))
		if err != nil || len(found) == 0 {
			return err
		}
		id, ref = found[0].ID, found[0].Ref
	}
	body.PipelineID, body.Ref = &id, &ref
	_, _, err := f.api.Commits.SetCommitStatus(f.cfg.Project, sha, body, sdk.WithContext(ctx))
	// GitLab refuses to repeat a state: the status already is what was asked.
	var e *sdk.ErrorResponse
	if errors.As(err, &e) && e.HasStatusCode(http.StatusBadRequest) && strings.Contains(string(e.Body), "Cannot transition status") {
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
		notes, err := gitlabclient.Pages(mrPath(id)+"/notes", func(page sdk.PaginationOptionFunc) ([]*sdk.Note, *sdk.Response, error) {
			return f.api.Notes.ListMergeRequestNotes(f.cfg.Project, int64(id), &sdk.ListMergeRequestNotesOptions{ListOptions: gitlabclient.FirstPage()}, sdk.WithContext(ctx), page)
		})
		if err != nil {
			return err
		}
		for _, n := range notes {
			if strings.Contains(n.Body, marker) {
				return nil
			}
		}
	}
	_, _, err := f.api.Notes.CreateMergeRequestNote(f.cfg.Project, int64(id), &sdk.CreateMergeRequestNoteOptions{Body: sdk.Ptr(inert(body))}, sdk.WithContext(ctx))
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
	// The SDK encodes LabelOptions as a string, while this operation accepts an array.
	request, err := f.api.NewRequest(http.MethodPut,
		"projects/"+url.PathEscape(f.cfg.Project)+mrPath(id),
		struct {
			RemoveLabels []string `json:"remove_labels"`
		}{[]string{f.cfg.Label}},
		[]sdk.RequestOptionFunc{sdk.WithContext(ctx)})
	if err != nil {
		return err
	}
	_, err = f.api.Do(request, nil)
	return err
}

func (f *Forge) Close(ctx context.Context, id int) error {
	_, _, err := f.api.MergeRequests.UpdateMergeRequest(f.cfg.Project, int64(id), &sdk.UpdateMergeRequestOptions{StateEvent: sdk.Ptr("close")}, sdk.WithContext(ctx))
	return err
}

func (f *Forge) UpsertIssue(ctx context.Context, title, body string, open bool) error {
	issues, err := gitlabclient.Pages("/issues", func(page sdk.PaginationOptionFunc) ([]*sdk.Issue, *sdk.Response, error) {
		return f.api.Issues.ListProjectIssues(f.cfg.Project, &sdk.ListProjectIssuesOptions{
			ListOptions: gitlabclient.FirstPage(), State: sdk.Ptr("opened"), Search: &title, In: sdk.Ptr("title"),
		}, sdk.WithContext(ctx), page)
	})
	if err != nil {
		return err
	}
	body = inert(body)
	for _, i := range issues {
		if i.Title != title {
			continue
		}
		update := &sdk.UpdateIssueOptions{}
		switch {
		case !open:
			update.StateEvent = sdk.Ptr("close")
		case i.Description != body:
			update.Description = &body
		default:
			return nil
		}
		_, _, err := f.api.Issues.UpdateIssue(f.cfg.Project, i.IID, update, sdk.WithContext(ctx))
		return err
	}
	if !open {
		return nil
	}
	_, _, err = f.api.Issues.CreateIssue(f.cfg.Project, &sdk.CreateIssueOptions{Title: &title, Description: &body}, sdk.WithContext(ctx))
	return err
}
