// Package tick runs one turn of the queue: read the record, observe, Step, write the record,
// carry out the effect, report. DESIGN.md "A tick" is this file.
package tick

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

// SlotReader returns the planned test ids and each commit's results for a finished replay.
type SlotReader func(ctx context.Context, head string) ([]string, []map[string]machine.TestResult, error)

type Queue struct {
	Forge     forge.Forge
	CI        ci.CI
	ReadSlots SlotReader
	Config    machine.Config
	Method    forge.MergeMethod
	Version   string // the binary's version, written with every record
	Log       io.Writer
}

// Result says what one tick did.
type Result struct {
	Phase   machine.Phase
	Reason  string
	Idle    bool // the queue has nothing to do until something changes outside it
	Stopped bool // the record cannot be read by this binary; the loop should exit
}

// record is the stored form of machine.Record.
type record struct {
	Version  int                       `json:"version"`
	Writer   string                    `json:"writer"`
	Phase    machine.Phase             `json:"phase"`
	Base     string                    `json:"base,omitempty"`
	Members  []member                  `json:"members,omitempty"`
	Key      string                    `json:"key,omitempty"`
	Head     string                    `json:"head,omitempty"`
	Commits  []string                  `json:"commits,omitempty"`
	Deadline time.Time                 `json:"deadline,omitzero"`
	Excluded map[int]machine.Exclusion `json:"excluded,omitempty"`
}

type member struct {
	ID   int    `json:"id"`
	Head string `json:"head"`
}

func encode(r machine.Record, writer string) ([]byte, error) {
	out := record{Version: machine.Version, Writer: writer, Phase: r.Phase, Base: r.Base, Key: r.Key,
		Head: r.Head, Commits: r.Commits, Deadline: r.Deadline, Excluded: r.Excluded}
	for _, m := range r.Members {
		out.Members = append(out.Members, member{m.ID, m.Head})
	}
	return json.MarshalIndent(out, "", "  ")
}

var errNewerRecord = errors.New("the record was written by a newer mq")

// decode returns an idle record for a missing or unreadable record: the state machine then
// starts over, and the unreadable one stays in the branch history.
func decode(data []byte) (machine.Record, string, error) {
	if data == nil {
		return machine.Record{Phase: machine.Idle}, "", nil
	}
	var in record
	if err := json.Unmarshal(data, &in); err != nil {
		return machine.Record{Phase: machine.Idle}, "the record could not be read and was reset", nil
	}
	if in.Version > machine.Version {
		return machine.Record{}, "", errNewerRecord
	}
	if in.Version < 1 {
		return machine.Record{Phase: machine.Idle}, "the record had no version and was reset", nil
	}
	out := machine.Record{Version: in.Version, Phase: in.Phase, Base: in.Base, Key: in.Key, Head: in.Head,
		Commits: in.Commits, Deadline: in.Deadline, Excluded: in.Excluded}
	for _, m := range in.Members {
		out.Members = append(out.Members, machine.Member{ID: m.ID, Head: m.Head})
	}
	return out, "", nil
}

// logLine is the one JSON line each tick writes.
type logLine struct {
	From     machine.Phase      `json:"from"`
	To       machine.Phase      `json:"to"`
	Reason   string             `json:"reason"`
	Effect   machine.EffectKind `json:"effect,omitempty"`
	Key      string             `json:"key,omitempty"`
	Members  []int              `json:"members,omitempty"`
	Excluded map[int]string     `json:"excluded,omitempty"` // newly excluded, with the reason
	Errors   []string           `json:"errors,omitempty"`
	Version  string             `json:"version"`
}

// Tick runs one turn. It returns an error when the record cannot be read or written, or
// main and the labelled PRs cannot be read. A failed CI read, effect or report is logged; the
// next tick retries it and the phase deadline bounds how long.
func (q Queue) Tick(ctx context.Context, now time.Time) (Result, error) {
	line := logLine{Version: q.Version}
	defer func() { _ = json.NewEncoder(q.Log).Encode(line) }()
	note := func(what string, err error) {
		if err != nil {
			line.Errors = append(line.Errors, fmt.Sprintf("%s: %v", what, err))
		}
	}

	data, commit, err := q.Forge.ReadRecord(ctx)
	if err != nil {
		note("read record", err)
		return Result{}, err
	}
	rec, resetReason, err := decode(data)
	if errors.Is(err, errNewerRecord) {
		line.Reason = err.Error()
		reportStopped(ctx, q, err.Error(), note)
		return Result{Reason: err.Error(), Stopped: true}, nil
	}
	line.From = rec.Phase

	obs := machine.Observation{Now: now}
	if obs.Main, err = q.Forge.Main(ctx); err != nil {
		note("read main", err)
		return Result{Phase: rec.Phase}, err
	}
	if obs.Changes, err = q.Forge.Changes(ctx); err != nil {
		note("read pull requests", err)
		return Result{Phase: rec.Phase}, err
	}
	// A main that moved on top of the head being published means the fast-forward landed.
	// Not knowing must not read as "main moved": that would batch the published PRs again.
	if rec.Phase == machine.Publishing && obs.Main != rec.Head {
		if obs.Landed, err = q.Forge.Contains(ctx, rec.Head, obs.Main); err != nil {
			note("compare main with the published head", err)
			return Result{Phase: rec.Phase}, err
		}
	}
	// Phase-specific reads that fail leave their field empty; the phase deadline still runs.
	var runs ci.Runs
	switch rec.Phase {
	case machine.Testing:
		runs, err = q.CI.Runs(ctx, rec.Head)
		note("read runs", err)
		obs.Runs = runs.State
	case machine.Replaying:
		replay, err := q.CI.Replay(ctx, rec.Key, rec.Head)
		note("read replay", err)
		obs.Replay = replay.State
		if replay.State == machine.RunPassed || replay.State == machine.RunFailed {
			tests, slots, err := q.ReadSlots(ctx, rec.Head)
			note("read replay results", err)
			mainRuns, mainErr := q.CI.Runs(ctx, rec.Base)
			note("read main's runs", mainErr)
			if err == nil && mainErr == nil {
				v := machine.Judge(tests, slots, rec.Members, mainRuns.State == machine.RunFailed)
				obs.Verdict = &v
			}
		}
	}

	prev := rec
	next, effect, reason := machine.Step(rec, obs, q.Config)
	if resetReason != "" {
		reason = resetReason + "; " + reason
	}
	if commit, err = q.write(ctx, prev, next, commit, reason, resetReason != ""); err != nil {
		note("write record", err)
		if errors.Is(err, forge.ErrNotFastForward) {
			line.Reason = "another tick moved the record first"
			return Result{Phase: rec.Phase, Reason: line.Reason}, nil
		}
		return Result{Phase: rec.Phase}, err
	}

	// BuildBatch returns the build, which goes to Step at once.
	if effect.Kind == machine.DoBuild {
		build, err := q.Forge.BuildBatch(ctx, effect.Key, effect.Base, effect.Members, q.Method)
		note("build batch", err)
		if err == nil {
			obs.Build = &build
			built, after, why := machine.Step(next, obs, q.Config)
			if commit, err = q.write(ctx, next, built, commit, why, false); err != nil {
				note("write record", err)
				if !errors.Is(err, forge.ErrNotFastForward) {
					return Result{Phase: next.Phase}, err
				}
			} else {
				next, effect, reason = built, after, reason+"; "+why
			}
		}
		if effect.Kind == machine.DoBuild {
			effect = machine.Effect{}
		}
	}

	switch effect.Kind {
	case machine.StartReplay:
		if len(runs.Failed) == 0 && rec.Phase != machine.Testing {
			runs, err = q.CI.Runs(ctx, effect.Head)
			note("read runs", err)
		}
		failed := runs.Failed
		note("start replay", q.CI.StartReplay(ctx, effect.Key, effect.Head, effect.Commits, failed))
	case machine.FastForward:
		err := q.Forge.FastForward(ctx, effect.Base, effect.Head)
		if !errors.Is(err, forge.ErrNotFastForward) {
			note("fast-forward", err)
		}
	}

	line.To, line.Reason, line.Effect, line.Key = next.Phase, reason, effect.Kind, next.Key
	for _, m := range next.Members {
		line.Members = append(line.Members, m.ID)
	}
	report(ctx, q, obs.Changes, prev, next, &runs, reason, note)
	for id, ex := range next.Excluded {
		if _, was := prev.Excluded[id]; !was {
			if line.Excluded == nil {
				line.Excluded = map[int]string{}
			}
			line.Excluded[id] = ex.Reason
		}
	}
	return Result{Phase: next.Phase, Reason: reason, Idle: next.Phase == machine.Idle && reason == "idle"}, nil
}

// write commits next as the record unless nothing in it changed.
func (q Queue) write(ctx context.Context, prev, next machine.Record, commit, reason string, force bool) (string, error) {
	if !force && commit != "" && equal(prev, next) {
		return commit, nil
	}
	data, err := encode(next, q.Version)
	if err != nil {
		return commit, err
	}
	return q.Forge.WriteRecord(ctx, data, commit, fmt.Sprintf("%s: %s\n\nmq %s", next.Phase, reason, q.Version))
}

func equal(a, b machine.Record) bool {
	ea, _ := encode(a, "")
	eb, _ := encode(b, "")
	return slices.Equal(ea, eb)
}
