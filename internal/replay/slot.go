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

// slot is replays/<head>/slot-<k>.json.
type slot struct {
	Index   int                           `json:"index"`
	Commit  string                        `json:"commit"`
	Results map[string]machine.TestResult `json:"results"` // every planned id
}

// withheld are removed from the environment of rerun commands: the code under test is the
// batch's, and none of it needs to write to the repository.
var withheld = []string{"MQ_PUSH_TOKEN", "MQ_FORGE_TOKEN", "GITHUB_TOKEN", "GH_TOKEN"}

// Slot is `mq slot [--head sha] <k>`. It checks out commit k of the plan, reruns each
// job's planned ids there and writes replays/<head>/slot-<k>.json. The head comes from
// --head or MQ_HEAD.
func Slot(ctx context.Context, s store.Store, args []string) error {
	flags := flag.NewFlagSet("slot", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	head := flags.String("head", os.Getenv("MQ_HEAD"), "batch head commit")
	if err := flags.Parse(args); err != nil || flags.NArg() != 1 {
		return errors.New("usage: mq slot --head sha <k>")
	}
	k, err := strconv.Atoi(flags.Arg(0))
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
	if k < 0 || k >= len(p.Commits) {
		return fmt.Errorf("slot %d is outside the plan's %d commits", k, len(p.Commits))
	}
	commit := p.Commits[k]
	if !isSHA(commit) {
		return errors.New("the plan holds an invalid commit SHA")
	}
	checkout := exec.CommandContext(ctx, "git", "checkout", "--detach", commit, "--")
	checkout.Stdout, checkout.Stderr = os.Stderr, os.Stderr
	if err := checkout.Run(); err != nil {
		return fmt.Errorf("checkout of slot %d (%s): %w", k, commit, err)
	}
	result := slot{Index: k, Commit: commit, Results: map[string]machine.TestResult{}}
	for _, job := range p.Jobs {
		got, err := rerun(ctx, job)
		if err != nil {
			return fmt.Errorf("%s: %w", JobID(job.Workflow, job.Name), err)
		}
		for id, r := range got {
			result.Results[id] = merge(result.Results[id], r)
		}
	}
	key, _ := replayKey(*head, "slot-"+strconv.Itoa(k)+".json")
	return putJSON(ctx, s, key, result)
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
	found, _, readErr := readJUnit(job.JUnit, job.TestID)
	if readErr != nil {
		fmt.Fprintf(os.Stderr, "mq slot: reading JUnit for %s: %v; its tests are absent\n", JobID(job.Workflow, job.Name), readErr)
		return results, nil
	}
	for _, id := range job.IDs {
		switch found[id] {
		case junit.Pass:
			results[id] = machine.Pass
		case junit.Fail:
			results[id] = machine.Fail
		}
	}
	return results, nil
}

// merge combines two results for one id from different jobs: a failure anywhere is a
// failure, and a pass beats a missing result.
func merge(a, b machine.TestResult) machine.TestResult {
	switch {
	case a == machine.Fail || b == machine.Fail:
		return machine.Fail
	case a == machine.Pass || b == machine.Pass:
		return machine.Pass
	}
	return machine.Absent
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

// ReadSlots returns the replay's planned test ids and one result map per plan commit. A slot
// that never reported, or reported for another commit, is nil. With no plan it returns no
// tests, which machine.Judge reads as undecided.
func ReadSlots(ctx context.Context, s store.Store, head string) (tests []string, slots []map[string]machine.TestResult, err error) {
	planKey, err := replayKey(head, "plan.json")
	if err != nil {
		return nil, nil, err
	}
	p, err := getJSON[plan](ctx, s, planKey)
	if err != nil || p == nil {
		return nil, nil, err
	}
	slots = make([]map[string]machine.TestResult, len(p.Commits))
	for k, commit := range p.Commits {
		key, _ := replayKey(head, "slot-"+strconv.Itoa(k)+".json")
		got, err := getJSON[slot](ctx, s, key)
		if err != nil {
			return nil, nil, err
		}
		if got != nil && got.Index == k && got.Commit == commit && got.Results != nil {
			slots[k] = got.Results
		}
	}
	return p.Tests, slots, nil
}
