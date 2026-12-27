// Package gitlabci implements ci.CI for GitLab. The combined pipeline is
// identified by batch ref and SHA. Replays run on the base
// branch with workflow:name set to "$MQ_REPLAY_NAME" for API replays.
package gitlabci

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/gitlabclient"
	"github.com/millstonehq/mergequeue/internal/gitlabjob"
	"github.com/millstonehq/mergequeue/internal/machine"
	sdk "gitlab.com/gitlab-org/api/client-go"
)

type Config struct {
	Project      string // group/subgroup/name or decimal project ID
	BaseBranch   string
	Required     []string // combined job names, each covering all its parallel shards
	BaseURL      string   // instance root, as for the GitLab forge
	Token        string   // api scope
	HTTPClient   *http.Client
	ReplayMarker string // pipeline name prefix, default "mq replay"
	TickMarker   string // value of MQ_TICK for a new tick pipeline
	// TickProject is the project whose CI runs the tick, and TickRef the branch its tick
	// pipelines run on; set both or neither. Neither runs the tick in Project on BaseBranch.
	TickProject string
	TickRef     string
}

type GitLabCI struct {
	api      *sdk.Client
	project  string
	base     string
	required []string
	marker   string
	tick     string
	// tickProject and tickRef locate the pipeline that runs the next tick.
	tickProject string
	tickRef     string
	effects     sync.Mutex // serialize lookup and dispatch within this repository's tick loop
}

var _ ci.CI = (*GitLabCI)(nil)

func New(cfg Config) (*GitLabCI, error) {
	if err := validProject(cfg.Project); err != nil {
		return nil, err
	}
	if cfg.BaseBranch == "" || len(cfg.Required) == 0 {
		return nil, errors.New("a base branch and at least one required job are needed")
	}
	for i, name := range cfg.Required {
		if strings.TrimSpace(name) == "" || slices.Contains(cfg.Required[:i], name) {
			return nil, errors.New("required job names must be non-empty and distinct")
		}
		if base := gitlabjob.JobBase(name); base != name && slices.Contains(cfg.Required, base) {
			return nil, errors.New("a required job already covers all of its shards")
		}
	}
	if cfg.ReplayMarker == "" {
		cfg.ReplayMarker = "mq replay"
	}
	if strings.TrimSpace(cfg.ReplayMarker) != cfg.ReplayMarker || strings.ContainsAny(cfg.ReplayMarker, "$\r\n") {
		return nil, errors.New("replay marker must be a literal, trimmed, single-line prefix")
	}
	if cfg.TickMarker == "" || strings.TrimSpace(cfg.TickMarker) != cfg.TickMarker || strings.ContainsAny(cfg.TickMarker, "$\r\n") {
		return nil, errors.New("tick marker must be a non-empty, trimmed, single-line literal")
	}
	tickProject, tickRef := cfg.Project, cfg.BaseBranch
	if cfg.TickProject != "" {
		if err := validProject(cfg.TickProject); err != nil {
			return nil, fmt.Errorf("tick project: %w", err)
		}
		if cfg.TickProject == cfg.Project {
			return nil, errors.New("the tick project must not be the project it queues for")
		}
		if cfg.TickRef == "" {
			return nil, errors.New("a tick project requires a tick ref")
		}
		tickProject, tickRef = cfg.TickProject, cfg.TickRef
	} else if cfg.TickRef != "" {
		return nil, errors.New("a tick ref requires a tick project")
	}
	if cfg.Token == "" {
		return nil, errors.New("GitLab API token is required")
	}
	api, err := gitlabclient.New(cfg.BaseURL, cfg.Token, cfg.HTTPClient)
	if err != nil {
		return nil, err
	}
	return &GitLabCI{api: api, project: cfg.Project, base: cfg.BaseBranch, required: slices.Clone(cfg.Required), marker: cfg.ReplayMarker, tick: cfg.TickMarker,
		tickProject: tickProject, tickRef: tickRef}, nil
}

func validProject(project string) error {
	if id, err := strconv.ParseUint(project, 10, 64); err != nil || id == 0 {
		if !strings.Contains(project, "/") || strings.HasPrefix(project, "/") || strings.HasSuffix(project, "/") {
			return errors.New("project must be a group/name path or numeric ID")
		}
	}
	return nil
}

func state(status string) machine.RunState {
	switch status {
	case "success":
		return machine.RunPassed
	case "failed", "canceled", "skipped":
		return machine.RunFailed
	default:
		return machine.RunRunning
	}
}

// Match the branches owned by machine.BatchBranch, including its 16-digit key.
var batchRef = regexp.MustCompile(`^mq/batch-[0-9a-f]{16}$`)

func (g *GitLabCI) batches(ctx context.Context, head string) ([]*sdk.PipelineInfo, error) {
	if head == "" {
		return nil, errors.New("head is required")
	}
	pipelines, err := gitlabclient.Pages("/pipelines", func(page sdk.PaginationOptionFunc) ([]*sdk.PipelineInfo, *sdk.Response, error) {
		return g.api.Pipelines.ListProjectPipelines(g.project, &sdk.ListProjectPipelinesOptions{ListOptions: gitlabclient.FirstPage(), SHA: &head}, sdk.WithContext(ctx), page)
	})
	if err != nil {
		return nil, err
	}
	// A fast-forward puts the same SHA on main. Its pipeline cannot qualify a batch.
	return slices.DeleteFunc(pipelines, func(p *sdk.PipelineInfo) bool {
		return p.SHA != head || !batchRef.MatchString(p.Ref)
	}), nil
}

type execution struct {
	*sdk.Job
	required string
	attempt  int // within this pipeline, for the report key
}

type batch struct {
	sdk.PipelineInfo
	jobs    []execution
	missing bool // a required job or one of its shards has yet to appear
}

// readBatch counts attempts by full job name within the newest batch pipeline.
func (g *GitLabCI) readBatch(ctx context.Context, head string) (batch, error) {
	pipelines, err := g.batches(ctx, head)
	if err != nil || len(pipelines) == 0 {
		return batch{}, err
	}
	var b batch
	for _, p := range pipelines {
		if p.ID <= 0 {
			return batch{}, errors.New("batch pipeline has no ID")
		}
		if p.ID > b.ID {
			b.PipelineInfo = *p
		}
	}
	path := fmt.Sprintf("/pipelines/%d/jobs", b.ID)
	jobs, err := gitlabclient.Pages(path, func(page sdk.PaginationOptionFunc) ([]*sdk.Job, *sdk.Response, error) {
		return g.api.Jobs.ListPipelineJobs(g.project, b.ID, &sdk.ListJobsOptions{ListOptions: gitlabclient.FirstPage(), IncludeRetried: sdk.Ptr(true)}, sdk.WithContext(ctx), page)
	})
	if err != nil {
		return batch{}, err
	}
	latest := make(map[string]execution)
	seen := make(map[int64]bool)
	for _, j := range jobs {
		if j.ID <= 0 || j.Name == "" || seen[j.ID] {
			return batch{}, fmt.Errorf("invalid or repeated job in pipeline %d", b.ID)
		}
		seen[j.ID] = true
		e := latest[j.Name]
		e.attempt++
		if e.Job == nil || j.ID > e.ID {
			e.Job = j
		}
		latest[j.Name] = e
	}
	for _, required := range g.required {
		names, complete, err := gitlabjob.RequiredJobs(required, latest)
		if err != nil {
			return batch{}, err
		}
		if !complete {
			b.missing = true
		}
		for _, name := range names {
			e := latest[name]
			if e.AllowFailure {
				return batch{}, fmt.Errorf("required job %q has allow_failure enabled", required)
			}
			e.required = required
			b.jobs = append(b.jobs, e)
		}
	}
	return b, nil
}

func (g *GitLabCI) Runs(ctx context.Context, head string) (ci.Runs, error) {
	b, err := g.readBatch(ctx, head)
	if err != nil {
		return ci.Runs{}, err
	}
	if b.ID == 0 {
		return ci.Runs{State: machine.RunNone}, nil
	}
	r := ci.Runs{State: machine.RunPassed, URL: b.WebURL}
	// Replaying existing jobs cannot establish a pass for a job that never ran.
	if b.missing && state(b.Status) != machine.RunRunning {
		return ci.Runs{State: machine.RunFailed, URL: b.WebURL}, nil
	}
	pending := b.missing
	for _, e := range b.jobs {
		switch state(e.Status) {
		case machine.RunRunning:
			pending = true
		case machine.RunFailed:
			r.State = machine.RunFailed
			// A skipped downstream job has no report. Keep the failure
			// of its required prerequisite as the evidence for replay.
			if e.Status == "skipped" {
				continue
			}
			r.Failed = append(r.Failed, ci.Job{
				Workflow: e.required, RunID: strconv.FormatInt(b.ID, 10), Attempt: e.attempt, Name: e.Name,
			})
		}
	}
	if pending {
		r.State = machine.RunRunning
		r.Failed = nil
	}
	return r, nil
}
