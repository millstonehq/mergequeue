package replay

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/junit"
	"github.com/millstonehq/mergequeue/internal/store"
)

// plan is replays/<head>/plan.json.
type plan struct {
	Head    string    `json:"head"`
	Commits []string  `json:"commits"` // main, then one per member: slot k runs at Commits[k]
	Tests   []string  `json:"tests"`   // union of every job's ids, sorted
	Jobs    []planJob `json:"jobs"`
}

type planJob struct {
	Workflow string   `json:"workflow"`
	RunID    string   `json:"run_id"`
	Attempt  int      `json:"attempt"`
	Name     string   `json:"name"`
	IDs      []string `json:"ids"`
	// Command reruns IDs. Empty when the job left no report: its id is absent in every slot.
	Command string `json:"command,omitempty"`
	// Whole: IDs is the single job id, which passes when Command exits 0. Otherwise each id's
	// result is read from the JUnit files matching JUnit.
	Whole  bool             `json:"whole"`
	JUnit  string           `json:"junit,omitempty"`
	TestID junit.Convention `json:"test_id,omitempty"`
}

// JobID is the test id that stands for a whole failed job.
func JobID(workflow, job string) string { return "job:" + workflow + "/" + job }

// Plan is `mq plan`. It reads every failed job's report and writes replays/<head>/plan.json,
// then prints the GitHub Actions output line `slots=[0,...,n]`, one entry per commit.
//
// Inputs come from --head, --commits (comma-separated) and --jobs (JSON array of ci.Job), or
// from MQ_HEAD, MQ_COMMITS and MQ_JOBS, which keeps workflow inputs out of shell text.
func Plan(ctx context.Context, s store.Store, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("plan", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	head := flags.String("head", os.Getenv("MQ_HEAD"), "batch head commit")
	commitList := flags.String("commits", os.Getenv("MQ_COMMITS"), "main, then each member's batch commit, comma-separated")
	jobList := flags.String("jobs", os.Getenv("MQ_JOBS"), "failed jobs as JSON")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("usage: mq plan --head sha --commits sha,sha,... --jobs json")
	}
	if !isSHA(*head) {
		return errors.New("--head must be a commit SHA")
	}
	p := plan{Head: *head, Commits: strings.Split(*commitList, ","), Tests: []string{}}
	for _, commit := range p.Commits {
		if !isSHA(commit) {
			return fmt.Errorf("--commits must be commit SHAs, got %q", commit)
		}
	}
	var failed []ci.Job
	if err := json.Unmarshal([]byte(*jobList), &failed); err != nil {
		return fmt.Errorf("--jobs must be a JSON array of failed jobs: %w", err)
	}
	seen := map[string]bool{}
	for _, job := range failed {
		prefix, err := reportPrefix(job.RunID, job.Attempt, job.Name)
		if err != nil {
			return fmt.Errorf("failed job %+v: %w", job, err)
		}
		if seen[prefix] {
			continue
		}
		seen[prefix] = true
		pj, err := planFor(ctx, s, prefix, job)
		if err != nil {
			return err
		}
		p.Jobs = append(p.Jobs, pj)
		p.Tests = append(p.Tests, pj.IDs...)
	}
	slices.Sort(p.Tests)
	p.Tests = slices.Compact(p.Tests)
	key, _ := replayKey(p.Head, "plan.json")
	if err := putJSON(ctx, s, key, p); err != nil {
		return err
	}
	slots := make([]string, len(p.Commits))
	for k := range slots {
		slots[k] = strconv.Itoa(k)
	}
	_, err := fmt.Fprintf(out, "slots=[%s]\n", strings.Join(slots, ","))
	return err
}

func planFor(ctx context.Context, s store.Store, prefix string, job ci.Job) (planJob, error) {
	pj := planJob{Workflow: job.Workflow, RunID: job.RunID, Attempt: job.Attempt, Name: job.Name}
	whole := func(command string) planJob {
		pj.IDs, pj.Command, pj.Whole = []string{JobID(job.Workflow, job.Name)}, command, true
		return pj
	}
	if strings.ContainsAny(job.Workflow+job.Name, "\r\n\x00") {
		return pj, errors.New("job names must be single lines")
	}
	r, err := getJSON[report](ctx, s, prefix+"report.json")
	if err != nil {
		return pj, err
	}
	if r == nil {
		return whole(""), nil
	}
	if r.Rerun == "" {
		return whole(r.Whole), nil
	}
	results := map[string]junit.Result{}
	for i := 0; i < r.Files; i++ {
		data, ok, err := s.Get(ctx, prefix+strconv.Itoa(i)+".xml")
		if err != nil {
			return pj, err
		}
		if !ok {
			return pj, fmt.Errorf("report %s lists %d JUnit files but %d.xml is missing", prefix, r.Files, i)
		}
		if err := junit.Parse(bytes.NewReader(data), r.ID, results); err != nil {
			return pj, fmt.Errorf("%s%d.xml: %w", prefix, i, err)
		}
	}
	for id, result := range results {
		if result != junit.Fail {
			continue
		}
		if !junit.SafeID(id) {
			return pj, errors.New("JUnit contains a test id unsafe for replay")
		}
		pj.IDs = append(pj.IDs, id)
	}
	if len(pj.IDs) == 0 {
		return whole(r.Whole), nil
	}
	slices.Sort(pj.IDs)
	pj.Command, pj.JUnit, pj.TestID = r.Rerun, r.JUnit, r.ID
	return pj, nil
}

func isSHA(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil && (len(s) == 40 || len(s) == 64)
}

func replayKey(head, name string) (string, error) {
	if !isSHA(head) {
		return "", errors.New("head must be a commit SHA")
	}
	return store.ReplayPrefix + head + "/" + name, nil
}
