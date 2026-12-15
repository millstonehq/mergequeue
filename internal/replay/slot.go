package replay

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/millstonehq/mergequeue/internal/junit"
	"github.com/millstonehq/mergequeue/internal/machine"
	"github.com/millstonehq/mergequeue/internal/store"
)

// slot is replays/<replay-id>/slot-<entry>.json.
type slot struct {
	Index   int                           `json:"index"`
	Commit  string                        `json:"commit"`
	Results map[string]machine.TestResult `json:"results"` // this job's planned ids
}

// withheld are removed from the environment of rerun commands: the code under test is the
// batch's, and none of it needs to write to the repository.
var withheld = []string{"MQ_PUSH_TOKEN", "MQ_FORGE_TOKEN", "GITHUB_TOKEN", "GH_TOKEN"}

// Slot runs one matrix entry at its planned commit. The head comes from --head or MQ_HEAD.
func Slot(ctx context.Context, s store.Store, args []string) error {
	flags := flag.NewFlagSet("slot", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	head := flags.String("head", os.Getenv("MQ_HEAD"), "replay identifier")
	if err := flags.Parse(args); err != nil || flags.NArg() != 1 {
		return errors.New("usage: mq slot --head replay-id <entry>")
	}
	entry, err := strconv.Atoi(flags.Arg(0))
	if err != nil {
		return errors.New("slot index must be an integer")
	}
	planKey, err := replayKey(*head, "plan.json")
	if err != nil {
		return err
	}
	p, err := getJSON[plan](ctx, s, planKey)
	if err != nil {
		return err
	}
	if p == nil {
		return fmt.Errorf("%s is missing: mq plan has not run for this head", planKey)
	}
	if entry < 0 || entry >= len(p.Jobs)*len(p.Commits) {
		return fmt.Errorf("slot %d is outside the replay plan", entry)
	}
	job := p.Jobs[entry/len(p.Commits)]
	commit := p.Commits[entry%len(p.Commits)]
	if !isSHA(commit) {
		return errors.New("the plan holds an invalid commit SHA")
	}
	checkout := exec.CommandContext(ctx, "git", "checkout", "--detach", commit, "--")
	checkout.Stdout, checkout.Stderr = os.Stderr, os.Stderr
	if err := checkout.Run(); err != nil {
		return fmt.Errorf("checkout of slot %d (%s): %w", entry, commit, err)
	}
	results, err := rerun(ctx, job)
	if err != nil {
		return fmt.Errorf("%s: %w", JobID(job.Workflow, job.Name), err)
	}
	key, _ := replayKey(*head, "slot-"+strconv.Itoa(entry)+".json")
	return putJSON(ctx, s, key, slot{Index: entry, Commit: commit, Results: results})
}

// rerun runs one job's command in the current checkout and returns a result for each of its
// ids. A command that cannot report a result leaves the id absent.
func rerun(ctx context.Context, job planJob) (map[string]machine.TestResult, error) {
	results := map[string]machine.TestResult{}
	for _, id := range job.IDs {
		results[id] = machine.Absent
	}
	if job.Command == "" {
		return results, nil
	}
	for _, id := range job.IDs {
		if strings.ContainsAny(id, "\r\n\x00") {
			return nil, errors.New("the plan holds a test id unsafe for replay")
		}
	}
	ids, err := os.CreateTemp("", "mq-test-ids-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(ids.Name())
	_, err = io.WriteString(ids, strings.Join(job.IDs, "\n")+"\n")
	if err := errors.Join(err, ids.Close()); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", job.Command)
	cmd.Env = append(childEnv(os.Environ()), "MQ_TEST_IDS_FILE="+ids.Name())
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	err = cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, err
	}
	if exit != nil && exit.ExitCode() < 0 {
		return results, nil
	}
	if job.Whole {
		r := machine.Pass
		if err != nil {
			r = machine.Fail
		}
		for _, id := range job.IDs {
			results[id] = r
		}
		return results, nil
	}
	found, documents, readErr := readJUnit(job.JUnit, job.TestID)
	if readErr != nil {
		fmt.Fprintf(os.Stderr, "mq slot: reading JUnit for %s: %v; its tests are absent\n", JobID(job.Workflow, job.Name), readErr)
		return results, nil
	}
	if len(documents) == 0 {
		return results, nil
	}
	extra := 0
	for id := range found {
		if _, requested := results[id]; !requested {
			extra++
		}
	}
	if extra > 0 {
		fmt.Fprintf(os.Stderr, "rerun ran %d tests that were not requested: the rerun command ignores $MQ_TEST_IDS_FILE\n", extra)
	}
	for _, id := range job.IDs {
		result, present := found[id]
		switch {
		case !present:
			results[id] = machine.NotFound
		case result == junit.Pass:
			results[id] = machine.Pass
		case result == junit.Fail:
			results[id] = machine.Fail
		}
	}
	return results, nil
}

func childEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if name == "MQ_TEST_IDS_FILE" || slices.Contains(withheld, name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// ReadSlots returns results in plan order. If an attempt lost its plan,
// use the most recent plan available. No plan leaves every job unanswered.
func ReadSlots(ctx context.Context, s store.Store, id string) ([]machine.JobResults, error) {
	base, attempt, err := parseReplayID(id)
	if err != nil {
		return nil, err
	}
	for n := attempt; n >= 1; n-- {
		key, _ := replayKey(attemptID(base, n), "plan.json")
		p, err := getJSON[plan](ctx, s, key)
		if err != nil {
			return nil, err
		}
		if p != nil {
			return readSlotAttempts(ctx, s, p, base, attempt)
		}
	}
	return nil, nil
}

// readSlotAttempts keeps the first answer to each test within a job and commit.
func readSlotAttempts(ctx context.Context, s store.Store, p *plan, base string, attempts int) ([]machine.JobResults, error) {
	jobs := make([]machine.JobResults, len(p.Jobs))
	for j, job := range p.Jobs {
		slots := make([]map[string]machine.TestResult, len(p.Commits))
		jobs[j] = machine.JobResults{Tests: job.IDs, Slots: slots}
		for k, commit := range p.Commits {
			results, err := job.readEntry(ctx, s, base, attempts, p.entry(j, k), commit)
			if err != nil {
				return nil, err
			}
			slots[k] = results
		}
	}
	return jobs, nil
}

func (j planJob) readEntry(ctx context.Context, s store.Store, base string, attempts, entry int, commit string) (map[string]machine.TestResult, error) {
	var results map[string]machine.TestResult
	for n := 1; n <= attempts && j.missing(results); n++ {
		key, _ := replayKey(attemptID(base, n), "slot-"+strconv.Itoa(entry)+".json")
		got, err := getJSON[slot](ctx, s, key)
		if err != nil {
			return nil, err
		}
		if got == nil || got.Index != entry || got.Commit != commit {
			continue
		}
		if results == nil {
			results = got.Results
			continue
		}
		for id, result := range got.Results {
			if !machine.Answered(results[id]) {
				results[id] = result
			}
		}
	}
	return results, nil
}
