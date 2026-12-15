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
	"github.com/millstonehq/mergequeue/internal/ignore"
	"github.com/millstonehq/mergequeue/internal/machine"
)

// SlotReader returns the planned test ids and each commit's results for a finished replay.
type SlotReader func(ctx context.Context, head string) ([]string, []map[string]machine.TestResult, error)

type Queue struct {
	Forge           forge.Forge
	Merger          forge.MemberMerger
	CI              ci.CI
	ReadSlots       SlotReader
	OrderReplayJobs func(context.Context, []ci.Job) ([]ci.Job, error)
	Config          machine.Config
	Method          forge.MergeMethod
	Ignore          ignore.Set // [ignore] paths
	Version         string     // the binary's version, written with every record
	Log             io.Writer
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
	Version       int                       `json:"version"`
	Writer        string                    `json:"writer"`
	Phase         machine.Phase             `json:"phase"`
	Base          string                    `json:"base,omitempty"`
	Members       []member                  `json:"members,omitempty"`
	Key           string                    `json:"key,omitempty"`
	Head          string                    `json:"head,omitempty"`
	Commits       []string                  `json:"commits,omitempty"`
	Deadline      time.Time                 `json:"deadline,omitzero"`
	Excluded      map[int]machine.Exclusion `json:"excluded,omitempty"`
	ReplayJobs    []ci.Job                  `json:"replay_jobs,omitempty"`
	ReplayRetry   int                       `json:"replay_retry,omitempty"`
	ReplayUnclear bool                      `json:"replay_unclear,omitempty"`
	ReplayRound   int                       `json:"replay_round,omitempty"`
	Candidate     *candidate                `json:"candidate,omitempty"`
}

type candidate struct {
	Base    string   `json:"base"`
	Head    string   `json:"head"`
	Commits []string `json:"commits"`
}

type member struct {
	ID   int    `json:"id"`
	Head string `json:"head"`
}

func encode(r machine.Record, writer string) ([]byte, error) {
	out := record{Version: machine.Version, Writer: writer, Phase: r.Phase, Base: r.Base, Key: r.Key,
		Head: r.Head, Commits: r.Commits, Deadline: r.Deadline, Excluded: r.Excluded,
		ReplayJobs: r.ReplayJobs, ReplayRound: r.ReplayRound, ReplayRetry: r.ReplayRetry, ReplayUnclear: r.ReplayUnclear}
	if c := r.Candidate; c != nil {
		out.Candidate = &candidate{Base: c.Base, Head: c.Head, Commits: c.Commits}
	}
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
	if in.ReplayRound < 0 || (in.ReplayRound != 0 && in.ReplayRound >= len(in.ReplayJobs)) ||
		in.ReplayRetry < 0 || in.ReplayRetry >= machine.MaxReplayAttempts ||
		(in.ReplayRetry > 0 && len(in.ReplayJobs) == 0) {
		return machine.Record{Phase: machine.Idle}, "the record held an invalid replay round and was reset", nil
	}
	out.ReplayJobs, out.ReplayRound = in.ReplayJobs, in.ReplayRound
	out.ReplayRetry, out.ReplayUnclear = in.ReplayRetry, in.ReplayUnclear
	if c := in.Candidate; c != nil {
		out.Candidate = &machine.Candidate{Base: c.Base, Head: c.Head, Commits: c.Commits}
	}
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
	Ignored  []string           `json:"ignored,omitempty"`  // ignored paths main changed since the batch's base
	Errors   []string           `json:"errors,omitempty"`
	Version  string             `json:"version"`
}

// Tick runs one turn. It returns an error when the record cannot be read or written, or
// a required input cannot be read. A failed input read still allows a deadline exit.
// The next tick retries failed CI reads, effects and reports until the phase deadline.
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
	changes, readErr := q.readInputs(ctx, rec, &obs, &line, note)
	// A failed prerequisite invalidates the whole observation. Phase-specific
	// reads that fail leave their field empty so the deadline still runs.
	var runs ci.Runs
	switch {
	case readErr != nil:
		obs = machine.Observation{Now: now, ReadFailed: true}
	case rec.Phase == machine.Publishing:
		if q.Config.LandViaAPI && now.After(rec.Deadline) {
			// A crash after the last merge can leave an expired record.
			obs.Landing, err = q.land(ctx, rec.Head, rec.Members, true)
			note("verify expired API landing", err)
		}
	case rec.Phase == machine.Testing:
		runs, err = q.CI.Runs(ctx, rec.Head)
		note("read runs", err)
		obs.Runs = runs.State
		if obs.Runs == machine.RunFailed && q.OrderReplayJobs != nil {
			obs.ReplayJobs, err = q.OrderReplayJobs(ctx, runs.Failed)
			note("order failed jobs", err)
			if err != nil {
				obs.Runs = machine.RunUnknown
			}
		}
	case rec.Phase == machine.Replaying:
		replay, err := q.CI.Replay(ctx, rec.Key, rec.ReplayID())
		note("read replay", err)
		obs.Replay = replay.State
		if replay.State == machine.RunPassed || replay.State == machine.RunFailed ||
			(len(rec.ReplayJobs) > 0 && replay.State == machine.RunRunning && now.After(rec.Deadline)) {
			tests, slots, err := q.ReadSlots(ctx, rec.ReplayID())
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
	if readErr != nil && next.Phase == prev.Phase {
		line.To, line.Reason = next.Phase, reason
		return Result{Phase: next.Phase, Reason: reason}, readErr
	}
	if resetReason != "" {
		reason = resetReason + "; " + reason
	}
	if commit, err = q.write(ctx, prev, next, commit, reason, resetReason != "" || effect.Kind != machine.None); err != nil {
		note("write record", err)
		if errors.Is(err, forge.ErrNotFastForward) {
			line.Reason = "another tick moved the record first"
			return Result{Phase: rec.Phase, Reason: line.Reason}, nil
		}
		return Result{Phase: rec.Phase}, err
	}

	// BuildCandidate's result goes to Step at once, as a build does.
	if effect.Kind == machine.DoCandidate {
		result, err := q.candidate(ctx, next, effect)
		note("rebuild on main", err)
		if err == nil {
			obs.Candidate = &result
			rebuilt, after, why := machine.Step(next, obs, q.Config)
			if commit, err = q.write(ctx, next, rebuilt, commit, why, after.Kind != machine.None); err != nil {
				note("write record", err)
				if !errors.Is(err, forge.ErrNotFastForward) {
					return Result{Phase: next.Phase}, err
				}
			} else {
				next, effect, reason = rebuilt, after, reason+"; "+why
			}
		}
		if effect.Kind == machine.DoCandidate {
			effect = machine.Effect{}
		}
	}

	// BuildBatch returns the build, which goes to Step at once.
	if effect.Kind == machine.DoBuild {
		method := q.Method
		if method == forge.Rebase {
			// CI and replay use one tree per member.
			method = forge.Squash
		}
		build, err := q.Forge.BuildBatch(ctx, effect.Key, effect.Base, effect.Members, method)
		note("build batch", err)
		if err == nil {
			obs.Build = &build
			built, after, why := machine.Step(next, obs, q.Config)
			if commit, err = q.write(ctx, next, built, commit, why, after.Kind != machine.None); err != nil {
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
		if effect.Job != nil {
			if obs.Replay == machine.RunRunning && prev.ReplayID() != next.ReplayID() {
				note("cancel expired replay", q.CI.Cancel(ctx, prev.ReplayID()))
			}
			note("start replay", q.CI.StartReplay(ctx, effect.Key, effect.Head, effect.Commits, []ci.Job{*effect.Job}))
			break
		}
		if len(runs.Failed) == 0 && rec.Phase != machine.Testing {
			runs, err = q.CI.Runs(ctx, effect.Head)
			note("read runs", err)
		}
		failed := runs.Failed
		note("start replay", q.CI.StartReplay(ctx, effect.Key, effect.Head, effect.Commits, failed))
	case machine.LandMembers:
		result, err := q.land(ctx, effect.Head, effect.Members, false)
		note("land through the forge API", err)
		if result != nil {
			obs.Landing = result
			landed, _, why := machine.Step(next, obs, q.Config)
			if _, err = q.write(ctx, next, landed, commit, why, false); err != nil {
				note("write record", err)
				if !errors.Is(err, forge.ErrNotFastForward) {
					return Result{Phase: next.Phase}, err
				}
				return Result{Phase: next.Phase, Reason: "another tick moved the record first"}, nil
			}
			next, reason = landed, why
		}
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
	if readErr == nil {
		report(ctx, q, changes, prev, next, &runs, reason, note)
	}
	for id, ex := range next.Excluded {
		if _, was := prev.Excluded[id]; !was {
			if line.Excluded == nil {
				line.Excluded = map[int]string{}
			}
			line.Excluded[id] = ex.Reason
		}
	}
	return Result{Phase: next.Phase, Reason: reason, Idle: next.Phase == machine.Idle && reason == "idle"}, readErr
}

// readInputs collects the observations required before any normal transition.
func (q Queue) readInputs(ctx context.Context, rec machine.Record, obs *machine.Observation, line *logLine, note func(string, error)) ([]forge.Change, error) {
	var err error
	if obs.Main, err = q.Forge.Main(ctx); err != nil {
		note("read main", err)
		return nil, err
	}
	changes, err := q.Forge.Changes(ctx)
	if err != nil {
		note("read pull requests", err)
		return nil, err
	}
	for _, change := range changes {
		obs.Changes = append(obs.Changes, change.Change)
	}
	// A main that moved on top of the head being published means the fast-forward landed.
	// Not knowing must not read as "main moved": that would batch the published PRs again.
	pubBase, pubHead := rec.Base, rec.Head
	if rec.Candidate != nil {
		pubBase, pubHead = rec.Candidate.Base, rec.Candidate.Head
	}
	if rec.Phase == machine.Publishing && !q.Config.LandViaAPI && obs.Main != pubHead {
		if obs.Landed, err = q.Forge.Contains(ctx, pubHead, obs.Main); err != nil {
			note("compare main with the published head", err)
			return nil, err
		}
	}
	if !q.Ignore.Empty() && !obs.Landed && obs.Main != pubBase && obs.Main != pubHead &&
		(rec.Phase == machine.Testing || rec.Phase == machine.Replaying || (rec.Phase == machine.Publishing && !q.Config.LandViaAPI)) {
		line.Ignored, err = q.readMainMove(ctx, rec, pubBase, obs, note)
		if err != nil {
			return nil, err
		}
	}
	return changes, nil
}

// readMainMove fills MainBehind and MainIgnorable for a main that is not the base being
// published from. It returns the ignored paths main changed since the batch's base.
func (q Queue) readMainMove(ctx context.Context, rec machine.Record, pubBase string, obs *machine.Observation, note func(string, error)) ([]string, error) {
	if rec.Phase == machine.Publishing {
		behind, err := q.Forge.Contains(ctx, obs.Main, pubBase)
		note("compare main with the base being published from", err)
		if obs.MainBehind = behind; err != nil || behind {
			return nil, err
		}
	}
	descends, err := q.Forge.Contains(ctx, rec.Base, obs.Main)
	note("compare main with the batch's base", err)
	if err != nil || !descends {
		return nil, err
	}
	diffs, err := q.diff(ctx, rec.Base, obs.Main)
	note("compare main's tree with the batch base's", err)
	if errors.Is(err, forge.ErrIncomplete) {
		return nil, nil
	}
	if err != nil || !forge.OnlyIgnored(diffs, q.Ignore) {
		return nil, err
	}
	obs.MainIgnorable = true
	var paths []string
	for _, d := range diffs {
		paths = append(paths, d.Path)
	}
	return paths, nil
}

// candidate rebuilds the batch on effect.Base and checks that its tree differs from the
// tested head's only at ignored paths. An error means no result: the next tick asks again.
func (q Queue) candidate(ctx context.Context, rec machine.Record, effect machine.Effect) (machine.CandidateResult, error) {
	build, err := q.Forge.BuildCandidate(ctx, effect.Key, effect.Base, effect.Members, q.Method)
	if err != nil {
		return machine.CandidateResult{}, err
	}
	result := machine.CandidateResult{Base: effect.Base, Head: build.Head, Commits: build.Commits}
	switch {
	case build.Conflict != 0:
		result.Rejected = fmt.Sprintf("#%d conflicts with main after a change at ignored paths", build.Conflict)
		return result, nil
	case build.AlreadyMerged != 0:
		result.Rejected = fmt.Sprintf("#%d is already on main", build.AlreadyMerged)
		return result, nil
	}
	diffs, err := q.diff(ctx, rec.Head, build.Head)
	if errors.Is(err, forge.ErrIncomplete) {
		result.Rejected = "the tree is too large to compare with the tested one"
		return result, nil
	}
	if err != nil {
		return machine.CandidateResult{}, err
	}
	if d, found := forge.FirstNotIgnored(diffs, q.Ignore); found {
		result.Rejected = fmt.Sprintf("%s differs from the tested tree after rebuilding on main", d.Path)
	}
	return result, nil
}

func (q Queue) diff(ctx context.Context, a, b string) ([]forge.Difference, error) {
	left, err := q.Forge.Tree(ctx, a)
	if err != nil {
		return nil, err
	}
	right, err := q.Forge.Tree(ctx, b)
	if err != nil {
		return nil, err
	}
	return forge.Diff(left, right), nil
}

// write commits next as the record unless neither a record change nor an effect needs a write.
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
