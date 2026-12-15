package gitlabci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/gitlabapi"
	"github.com/millstonehq/mergequeue/internal/machine"
)

// The pipeline runs on the base branch. Its name carries the complete
// machine.Record.ReplayID, including any round and attempt suffixes.
func (g *GitLabCI) replayName(head string) string { return g.marker + " " + head }

func (g *GitLabCI) findReplay(ctx context.Context, head string) (*pipeline, error) {
	if head == "" {
		return nil, errors.New("a replay needs a head")
	}
	name := g.replayName(head)
	runs, err := gitlabapi.All[pipeline](ctx, g.api, "/pipelines", url.Values{
		"ref": {g.base}, "source": {"api"}, "name": {name},
	})
	if err != nil {
		return nil, err
	}
	var newest *pipeline
	for _, p := range runs {
		if p.Ref == g.base && p.Source == "api" && p.Name == name && (newest == nil || p.ID > newest.ID) {
			newest = &p
		}
	}
	return newest, nil
}

func (g *GitLabCI) Replay(ctx context.Context, key, head string) (ci.Replay, error) {
	p, err := g.findReplay(ctx, head)
	if err != nil {
		return ci.Replay{}, err
	}
	if p == nil {
		return ci.Replay{State: machine.RunNone}, nil
	}
	return ci.Replay{State: state(p.Status), URL: p.URL}, nil
}

type variable struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func (g *GitLabCI) dispatch(ctx context.Context, vars ...variable) (pipeline, error) {
	body := struct {
		Ref       string     `json:"ref"`
		Variables []variable `json:"variables"`
	}{g.base, vars}
	var created pipeline
	_, err := g.api.Do(ctx, http.MethodPost, "/pipeline", nil, body, &created)
	return created, err
}

// Redispatch starts another serialized tick job before this one times out.
func (g *GitLabCI) Redispatch(ctx context.Context) error {
	_, err := g.dispatch(ctx, variable{"MQ_TICK", g.tick})
	return err
}

// StartReplay dispatches the base branch's plan and slot jobs once per replay ID.
func (g *GitLabCI) StartReplay(ctx context.Context, key, head string, commits []string, failed []ci.Job) error {
	if key == "" || len(commits) == 0 {
		return errors.New("a replay needs the batch key and its commits")
	}
	g.effects.Lock()
	defer g.effects.Unlock()
	existing, err := g.findReplay(ctx, head)
	if err != nil || existing != nil {
		return err
	}
	if failed == nil {
		failed = []ci.Job{}
	}
	jobs, err := json.Marshal(failed)
	if err != nil {
		return err
	}
	name := g.replayName(head)
	created, err := g.dispatch(ctx, variable{"MQ_REPLAY_NAME", name}, variable{"MQ_KEY", key},
		variable{"MQ_HEAD", head}, variable{"MQ_COMMITS", strings.Join(commits, ",")}, variable{"MQ_JOBS", string(jobs)})
	if err != nil {
		return err
	}
	// Some create responses omit name. Verify that the next tick can find it.
	if created.Name == "" {
		found, err := g.findReplay(ctx, head)
		if err != nil {
			return err
		}
		if found != nil && found.ID == created.ID {
			return nil
		}
	}
	if created.Name != name {
		return fmt.Errorf("replay pipeline %d has the wrong name: set workflow:name to $MQ_REPLAY_NAME", created.ID)
	}
	return nil
}

// Cancel takes either a batch SHA or a single replay ID. The tick cancels
// an expired attempt separately so a later attempt can keep running.
func (g *GitLabCI) Cancel(ctx context.Context, head string) error {
	var batches []pipeline
	var err error
	if !strings.Contains(head, "-r") {
		batches, err = g.batches(ctx, head)
	}
	replay, replayErr := g.findReplay(ctx, head)
	errs := []error{err, replayErr}
	if replay != nil {
		batches = append(batches, *replay)
	}
	for _, p := range batches {
		if state(p.Status) != machine.RunRunning || p.Status == "canceling" {
			continue
		}
		path := fmt.Sprintf("/pipelines/%d/cancel", p.ID)
		if _, err := g.api.Do(ctx, http.MethodPost, path, nil, nil, nil); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
