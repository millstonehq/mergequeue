package replay

import (
	"bytes"
	"cmp"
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
	"github.com/millstonehq/mergequeue/internal/machine"
	"github.com/millstonehq/mergequeue/internal/store"
)

// plan is replays/<replay-id>/plan.json.
type plan struct {
	Head    string    `json:"head"`
	Commits []string  `json:"commits"` // main, then one per member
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

func (j planJob) missing(results map[string]machine.TestResult) bool {
	return slices.ContainsFunc(j.IDs, func(id string) bool { return !machine.Answered(results[id]) })
}

// Each job owns a consecutive block of entries, one per commit.
func (p *plan) entry(job, commit int) int { return job*len(p.Commits) + commit }

// JobID is the test id that stands for a whole failed job.
func JobID(workflow, job string) string { return "job:" + workflow + "/" + job }

// Plan is `mq plan`. It reads the failed job reports, writes replays/<replay-id>/plan.json,
// and prints a slots matrix for the job and commit pairs still missing answers.
//
// Inputs come from --head, --commits (comma-separated) and --jobs (JSON array of ci.Job), or
// from MQ_HEAD, MQ_COMMITS and MQ_JOBS, which keeps workflow inputs out of shell text.
func Plan(ctx context.Context, s store.Store, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("plan", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	head := flags.String("head", os.Getenv("MQ_HEAD"), "replay identifier")
	commitList := flags.String("commits", os.Getenv("MQ_COMMITS"), "main, then each member's batch commit, comma-separated")
	jobList := flags.String("jobs", os.Getenv("MQ_JOBS"), "failed jobs as JSON")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("usage: mq plan --head replay-id --commits sha,sha,... --jobs json")
	}
	base, attempt, err := parseReplayID(*head)
	if err != nil {
		return err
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
	answers, err := readSlotAttempts(ctx, s, &p, base, attempt-1)
	if err != nil {
		return err
	}
	var slots []string
	for j, job := range p.Jobs {
		if attempt > 1 && job.Command == "" {
			continue
		}
		for k, results := range answers[j].Slots {
			if job.missing(results) {
				slots = append(slots, strconv.Itoa(p.entry(j, k)))
			}
		}
	}
	_, err = fmt.Fprintf(out, "slots=[%s]\n", strings.Join(slots, ","))
	return err
}

// OrderJobs puts jobs with failing test IDs first, then orders by workflow and job name.
func OrderJobs(ctx context.Context, s store.Store, failed []ci.Job) ([]ci.Job, error) {
	plans := make(map[ci.Job]planJob, len(failed))
	jobs := make([]ci.Job, 0, len(failed))
	for _, job := range failed {
		if _, seen := plans[job]; seen {
			continue
		}
		prefix, err := reportPrefix(job.RunID, job.Attempt, job.Name)
		if err != nil {
			return nil, err
		}
		p, err := planFor(ctx, s, prefix, job)
		if err != nil {
			return nil, err
		}
		plans[job] = p
		jobs = append(jobs, job)
	}
	slices.SortStableFunc(jobs, func(a, b ci.Job) int {
		if plans[a].Whole != plans[b].Whole {
			if plans[a].Whole {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(a.Workflow, b.Workflow), cmp.Compare(a.Name, b.Name))
	})
	for i, job := range jobs {
		jobs[i].Unavailable = plans[job].Command == ""
	}
	return jobs, nil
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
	if job.Unavailable {
		return whole(""), nil
	}
	r, err := getJSON[report](ctx, s, prefix+"report.json")
	if err != nil {
		return pj, err
	}
	wholeWithStart := func(fallback string) (planJob, error) {
		start, err := getJSON[startReport](ctx, s, prefix+"start.json")
		if err != nil {
			return pj, err
		}
		if start != nil && start.Rerun != "" {
			return whole(start.Rerun), nil
		}
		return whole(fallback), nil
	}
	if r == nil {
		return wholeWithStart("")
	}
	if r.Files == 0 {
		return wholeWithStart(r.Whole)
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
		if len(results) == 0 {
			return wholeWithStart(r.Whole)
		}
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

func replayKey(id, name string) (string, error) {
	if _, _, err := parseReplayID(id); err != nil {
		return "", err
	}
	return store.ReplayPrefix + id + "/" + name, nil
}

func parseReplayID(id string) (base string, attempt int, err error) {
	base, suffix, hasAttempt := strings.Cut(id, "-a")
	sha, number, hasRound := strings.Cut(base, "-r")
	if !isSHA(sha) {
		return "", 0, errors.New("replay identifier must start with a commit SHA")
	}
	if hasRound {
		n, err := strconv.Atoi(number)
		if err != nil || n < 1 || strconv.Itoa(n) != number {
			return "", 0, errors.New("invalid replay round")
		}
	}
	if !hasAttempt {
		return base, 1, nil
	}
	attempt, err = strconv.Atoi(suffix)
	if err != nil || attempt < 2 || attempt > machine.MaxReplayAttempts || strconv.Itoa(attempt) != suffix {
		return "", 0, errors.New("invalid replay attempt")
	}
	return base, attempt, nil
}

func attemptID(base string, attempt int) string {
	if attempt == 1 {
		return base
	}
	return base + "-a" + strconv.Itoa(attempt)
}
