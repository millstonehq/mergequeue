// Package tick observes the queue and executes one decision.
package tick

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/core"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/store"
)

type Queue struct {
	Forge          forge.Forge
	CI             ci.CI
	Store          store.Store
	Config         core.Config
	BaseDriftPaths []string
}

func read[T any](ctx context.Context, s store.Store, key string) (*T, error) {
	data, found, err := s.Get(ctx, key)
	if err != nil || !found {
		return nil, err
	}
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, fmt.Errorf("invalid queue record at %s", key)
	}
	return &value, nil
}

func write(ctx context.Context, s store.Store, key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.Put(ctx, key, data)
}

func decisionKey(key string) string { return store.DecisionPrefix + key + ".json" }

const buildKey = "runs/pending-build.json"

type pendingBuild struct {
	Base    string
	Members []core.Member
}

type decisionRecord struct {
	core.Decision
	Refusal string `json:"refusal,omitempty"`
}

func matchesAny(patterns []string, file string) bool {
	for _, pattern := range patterns {
		if doublestar.MatchUnvalidated(pattern, file) {
			return true
		}
	}
	return false
}

func (q Queue) observe(ctx context.Context, now time.Time) (core.Snapshot, *decisionRecord, *core.Action, error) {
	s := core.Snapshot{Now: now, Config: q.Config, Limit: q.Config.JobTimeout}
	var err error
	s.Base, err = q.Forge.BaseHead(ctx)
	if err != nil {
		return s, nil, nil, err
	}
	s.Changes, err = q.Forge.Changes(ctx)
	if err != nil {
		return s, nil, nil, err
	}
	s.Batch, err = q.Forge.OpenBatch(ctx)
	if err != nil {
		return s, nil, nil, err
	}
	if s.Batch == nil {
		_, s.BaseFails, err = q.Store.Get(ctx, store.BaseFailsPrefix+s.Base+".json")
		if err != nil {
			return s, nil, nil, err
		}
		members, key := core.CandidateKey(s.Base, s.Changes, s.Config)
		if len(members) == 0 || s.BaseFails {
			return s, nil, nil, nil
		}
		record, err := read[decisionRecord](ctx, q.Store, decisionKey(key))
		if record != nil {
			s.Decision = &record.Decision
		}
		return s, record, nil, err
	}
	b := s.Batch
	record, err := read[decisionRecord](ctx, q.Store, decisionKey(b.Key))
	if record != nil {
		s.Decision = &record.Decision
	}
	if err != nil || record != nil {
		return s, record, nil, err
	}
	publish, err := read[core.Action](ctx, q.Store, store.RunPrefix+b.Key+"/publish.json")
	if err != nil {
		return s, nil, nil, err
	}
	s.CI, err = q.CI.BatchRun(ctx, b)
	if err != nil {
		return s, nil, nil, err
	}
	if s.CI != nil && !s.CI.Passed {
		s.Replay, err = q.CI.ReplayRun(ctx, b, s.CI)
		if err != nil {
			return s, nil, nil, err
		}
		s.Verdict, err = read[core.Verdict](ctx, q.Store, store.RunPrefix+b.Key+"/verdict.json")
		if err != nil {
			return s, nil, nil, err
		}
	}
	if publish != nil {
		return s, nil, publish, nil
	}
	if b.Base != s.Base {
		paths, err := q.Forge.ChangedPaths(ctx, b.Base, s.Base)
		if err != nil {
			return s, nil, nil, err
		}
		s.BaseDrift = true
		for _, changed := range paths {
			if !matchesAny(q.BaseDriftPaths, changed) {
				s.BaseDrift = false
				break
			}
		}
	}
	durations, err := q.CI.RecentBatchDurations(ctx, 20)
	if err != nil {
		return s, nil, nil, err
	}
	var slowest int64
	for _, duration := range durations {
		slowest = max(slowest, duration)
	}
	s.Limit += 3 * time.Duration(slowest)
	return s, nil, nil, nil
}

func (q Queue) Tick(ctx context.Context, now time.Time, log io.Writer) (action core.Action, err error) {
	entry := struct {
		Base    string          `json:"base"`
		Batch   string          `json:"batch,omitempty"`
		Queued  int             `json:"queued"`
		CI      core.RunState   `json:"ci,omitempty"`
		Replay  core.RunState   `json:"replay,omitempty"`
		Action  core.ActionKind `json:"action,omitempty"`
		Outcome core.Outcome    `json:"outcome,omitempty"`
		Failed  bool            `json:"failed"`
	}{}
	defer func() {
		entry.Failed = err != nil
		logErr := json.NewEncoder(log).Encode(entry)
		if err == nil {
			err = logErr
		}
	}()
	pending, err := read[pendingBuild](ctx, q.Store, buildKey)
	if err != nil {
		return action, err
	}
	if pending != nil && len(pending.Members) != 0 {
		base, err := q.Forge.BaseHead(ctx)
		if err != nil {
			return action, err
		}
		if pending.Base == base {
			action.Kind = core.ActBuild
			entry.Base, entry.Action = base, action.Kind
			return action, q.finishBuild(ctx, pending)
		}
		if err := write(ctx, q.Store, buildKey, pendingBuild{}); err != nil {
			return action, err
		}
	}
	s, record, publish, err := q.observe(ctx, now)
	entry.Base, entry.Queued = s.Base, len(s.Changes)
	if s.Batch != nil {
		entry.Batch = s.Batch.Key
	}
	if s.CI != nil {
		entry.CI = s.CI.State
	}
	if s.Replay != nil {
		entry.Replay = s.Replay.State
	}
	if err != nil {
		return action, err
	}

	// Recovery completes a persisted action even if its effects changed the observed base or labels.
	if record != nil && s.Batch != nil {
		action.Kind = core.ActApply
		entry.Action, entry.Outcome = action.Kind, record.Outcome
		return action, q.finish(ctx, s.Batch, record)
	}
	if publish != nil {
		action = *publish
	} else {
		action = core.Decide(s)
	}
	entry.Action = action.Kind
	entry.Outcome, err = q.act(ctx, s, action, record)
	return action, err
}

func (q Queue) act(ctx context.Context, s core.Snapshot, a core.Action, prior *decisionRecord) (core.Outcome, error) {
	switch a.Kind {
	case core.ActWait:
		return "", nil
	case core.ActApply:
		return prior.Outcome, q.finish(ctx, nil, prior)
	case core.ActBuild:
		pending := pendingBuild{Base: s.Base, Members: a.Members}
		if err := write(ctx, q.Store, buildKey, pending); err != nil {
			return "", err
		}
		return "", q.finishBuild(ctx, &pending)
	case core.ActDiscard:
		return "", q.Forge.DeleteBatch(ctx, s.Batch)
	case core.ActStartCI:
		return "", q.CI.StartBatch(ctx, s.Batch)
	case core.ActStartReplay:
		return "", q.CI.StartReplay(ctx, s.Batch, s.CI)
	case core.ActPublish, core.ActEject, core.ActRecord:
	default:
		return "", fmt.Errorf("unknown queue action %q", a.Kind)
	}

	b := s.Batch
	d := decisionRecord{Decision: core.Decision{
		Key: b.Key, Base: b.Base, Members: b.Members, At: s.Now, Outcome: a.Outcome, Ejected: a.Eject, Tests: a.Tests,
	}}
	if s.CI != nil {
		d.CIRun = s.CI.ID
	}
	if s.Replay != nil {
		d.ReplayRun = s.Replay.ID
	}
	if a.Kind == core.ActPublish {
		if err := write(ctx, q.Store, store.RunPrefix+b.Key+"/publish.json", a); err != nil {
			return "", err
		}
		for i, member := range b.Members {
			merged, err := q.Forge.Merged(ctx, member.ID)
			if err != nil {
				return "", err
			}
			if merged {
				continue
			}
			merged, reason, err := q.Forge.Merge(ctx, member.ID, member.Head)
			if err != nil {
				return "", err
			}
			if !merged {
				d.Outcome, d.Members, d.Ejected = core.OutcomeMerged, b.Members[:i], []int{member.ID}
				d.Refusal = reason
				break
			}
		}
	}
	if err := write(ctx, q.Store, decisionKey(b.Key), d); err != nil {
		return "", err
	}
	return d.Outcome, q.finish(ctx, b, &d)
}

func (q Queue) finishBuild(ctx context.Context, pending *pendingBuild) error {
	batch, conflicts, err := q.Forge.BuildBatch(ctx, pending.Base, pending.Members)
	if err != nil {
		return err
	}
	for _, id := range conflicts {
		if err := q.Forge.Eject(ctx, id, "Merge queue: squash conflict"); err != nil {
			return err
		}
	}
	if err := write(ctx, q.Store, buildKey, pendingBuild{}); err != nil {
		return err
	}
	if batch == nil {
		return nil
	}
	return q.CI.StartBatch(ctx, batch)
}

func (q Queue) finish(ctx context.Context, batch *core.Batch, d *decisionRecord) error {
	for _, id := range d.Ejected {
		comment := fmt.Sprintf("Merge queue: %s (batch %s, CI %s, replay %s)", d.Outcome, d.Key, d.CIRun, d.ReplayRun)
		if d.Outcome == core.OutcomeMerged {
			comment = "Merge queue: merge refused: " + d.Refusal
		}
		if err := q.Forge.Eject(ctx, id, comment); err != nil {
			return err
		}
	}
	switch d.Outcome {
	case core.OutcomeBaseFails:
		if err := write(ctx, q.Store, store.BaseFailsPrefix+d.Base+".json", d.Decision); err != nil {
			return err
		}
		if err := q.Forge.FileIssue(ctx, "Merge queue: tests fail on base "+d.Base,
			"Replay reproduced the failure on the base commit. Batch: "+d.Key, nil); err != nil {
			return err
		}
	case core.OutcomeFlake:
		for _, test := range d.Tests {
			title := flakeTitle(test)
			if err := q.Forge.FileIssue(ctx, title, "Replay passed at every commit. Batch: "+d.Key, nil); err != nil {
				return err
			}
		}
	}
	if batch != nil {
		return q.Forge.DeleteBatch(ctx, batch)
	}
	return nil
}

func flakeTitle(id string) string {
	const prefix = "Merge queue: flaky test "
	const maxIDChars = 199 - len(prefix)
	chars := []rune(id)
	return prefix + string(chars[:min(len(chars), maxIDChars)])
}

// Status is the alert payload for a repository.
type Status struct {
	LastDecisionTime *time.Time `json:"last_decision_time"`
	QueueDepth       int        `json:"queue_depth"`
}

func (q Queue) Status(ctx context.Context) (Status, error) {
	var status Status
	changes, err := q.Forge.Changes(ctx)
	if err != nil {
		return status, err
	}
	status.QueueDepth = len(changes)
	keys, err := q.Store.List(ctx, store.DecisionPrefix)
	if err != nil {
		return status, err
	}
	for _, key := range keys {
		d, err := read[core.Decision](ctx, q.Store, key)
		if err != nil {
			return status, err
		}
		if d != nil && (status.LastDecisionTime == nil || d.At.After(*status.LastDecisionTime)) {
			status.LastDecisionTime = &d.At
		}
	}
	return status, nil
}
