package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/core"
	"github.com/millstonehq/mergequeue/internal/junit"
	"github.com/millstonehq/mergequeue/internal/store"
)

type reportRecord struct {
	Rerun string           `json:"rerun"`
	Whole string           `json:"whole"`
	JUnit string           `json:"junit"`
	ID    junit.Convention `json:"test_id"`
	Files int              `json:"files"`
}

type replayPlan struct {
	Commits     []string     `json:"commits"`
	Tests       []string     `json:"tests"`
	Report      reportRecord `json:"report"`
	WholeJob    bool         `json:"whole_job"`
	WorkflowRef string       `json:"workflow_ref,omitempty"`
	JobName     string       `json:"job_name,omitempty"`
}

func putJSON(ctx context.Context, s store.Store, key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.Put(ctx, key, data)
}

func getJSON[T any](ctx context.Context, s store.Store, key string) (*T, error) {
	data, ok, err := s.Get(ctx, key)
	if err != nil || !ok {
		return nil, err
	}
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, fmt.Errorf("invalid JSON record at %s", key)
	}
	return &value, nil
}

func reportPrefix(run string, attempt int, job string) (string, error) {
	if run == "" || strings.ContainsAny(run, "/\\") || run == "." || run == ".." || attempt < 1 ||
		job == "" || strings.Contains(job, "\\") {
		return "", errors.New("report requires valid run, attempt and job")
	}
	for _, part := range strings.Split(job, "/") {
		if part == "" || part == "." || part == ".." {
			return "", errors.New("invalid job name")
		}
	}
	return fmt.Sprintf("%s%s/%d/%s/", store.ReportPrefix, run, attempt, job), nil
}

func readJUnit(pattern string, convention junit.Convention) (map[string]junit.Result, [][]byte, error) {
	files, err := junitFiles(pattern)
	if err != nil {
		return nil, nil, err
	}
	results := make(map[string]junit.Result)
	documents := make([][]byte, 0, len(files))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, nil, err
		}
		if err = junit.Parse(bytes.NewReader(data), convention, results); err != nil {
			return nil, nil, err
		}
		documents = append(documents, data)
	}
	for id := range results {
		if !junit.SafeID(id) {
			return nil, nil, errors.New("JUnit contains a test id unsafe for replay")
		}
	}
	return results, documents, nil
}

func junitFiles(pattern string) ([]string, error) {
	if !strings.Contains(pattern, "**") {
		return filepath.Glob(pattern)
	}
	// Match recursive glob segments at zero or more directory levels.
	prefix, suffix, _ := strings.Cut(pattern, "**")
	if (prefix != "" && !strings.HasSuffix(prefix, "/")) || !strings.HasPrefix(suffix, "/") {
		return nil, errors.New("recursive wildcard must be a directory segment")
	}
	roots, err := filepath.Glob(filepath.Clean(prefix))
	if err != nil {
		return nil, err
	}
	var files []string
	for _, root := range roots {
		err := filepath.WalkDir(root, func(dir string, entry os.DirEntry, err error) error {
			if err != nil || !entry.IsDir() {
				return err
			}
			matches, err := junitFiles(filepath.Join(dir, suffix[1:]))
			files = append(files, matches...)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}

func uploadReport(ctx context.Context, s store.Store, prefix string, r reportRecord) error {
	if r.Whole == "" {
		return errors.New("report requires a whole-job command")
	}
	if r.JUnit == "" && r.Rerun == "" {
		return putJSON(ctx, s, prefix+"report.json", r)
	}
	if r.JUnit == "" || r.Rerun == "" || !r.ID.Valid() {
		return errors.New("JUnit reporting requires junit, rerun and a valid test-id convention")
	}
	_, documents, err := readJUnit(r.JUnit, r.ID)
	if err != nil {
		return err
	}
	r.Files = len(documents)
	for i, data := range documents {
		if err := s.Put(ctx, prefix+strconv.Itoa(i)+".xml", data); err != nil {
			return err
		}
	}
	return putJSON(ctx, s, prefix+"report.json", r)
}

func writePlan(ctx context.Context, s store.Store, batch *core.Batch, jobs []ci.Job) error {
	jobs = slices.DeleteFunc(slices.Clone(jobs), func(job ci.Job) bool { return job.Passed })
	slices.SortStableFunc(jobs, func(a, b ci.Job) int {
		if n := strings.Compare(a.Workflow, b.Workflow); n != 0 {
			return n
		}
		return strings.Compare(a.Name, b.Name)
	})
	if len(jobs) == 0 {
		return errors.New("batch run has no failed job")
	}
	job := jobs[0]
	prefix, err := reportPrefix(job.RunID, job.Attempt, job.Name)
	if err != nil {
		return err
	}
	report, err := getJSON[reportRecord](ctx, s, prefix+"report.json")
	if err != nil {
		return err
	}
	if report == nil {
		if job.WorkflowRef == "" {
			return errors.New("failed job report is missing")
		}
		report = &reportRecord{}
	}
	results := make(map[string]junit.Result)
	for i := 0; i < report.Files; i++ {
		data, ok, err := s.Get(ctx, prefix+strconv.Itoa(i)+".xml")
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("failed job report is incomplete")
		}
		if err := junit.Parse(bytes.NewReader(data), report.ID, results); err != nil {
			return err
		}
	}
	plan := replayPlan{Commits: []string{batch.Base}, Report: *report}
	for _, member := range batch.Members {
		plan.Commits = append(plan.Commits, member.Commit)
	}
	for id, result := range results {
		if !junit.SafeID(id) {
			return errors.New("JUnit contains a test id unsafe for replay")
		}
		if result == junit.Fail {
			plan.Tests = append(plan.Tests, id)
		}
	}
	slices.Sort(plan.Tests)
	if len(plan.Tests) == 0 {
		plan.WholeJob = true
		plan.WorkflowRef, plan.JobName = job.WorkflowRef, job.Name
		plan.Tests = []string{"job:" + job.Workflow + "/" + job.Name}
	}
	return putJSON(ctx, s, store.RunPrefix+batch.Key+"/plan.json", plan)
}

func writeSlot(ctx context.Context, s store.Store, prefix string, plan *replayPlan, index int) error {
	if index < 0 {
		return errors.New("slot index is outside the replay plan")
	}
	if index >= len(plan.Commits) {
		return nil
	}
	for _, id := range plan.Tests {
		if !junit.SafeID(id) {
			return errors.New("replay plan contains an unsafe test id")
		}
	}
	commit := plan.Commits[index]
	if _, err := hex.DecodeString(commit); err != nil || (len(commit) != 40 && len(commit) != 64) {
		return errors.New("replay plan contains an invalid commit SHA")
	}
	if plan.WholeJob && len(plan.Tests) != 1 {
		return errors.New("whole-job replay requires exactly one id")
	}
	if err := exec.CommandContext(ctx, "git", "checkout", "--detach", commit, "--").Run(); err != nil {
		return fmt.Errorf("checkout for slot %d: %w", index, err)
	}
	ids, err := os.CreateTemp("", "mq-test-ids-*")
	if err != nil {
		return err
	}
	defer os.Remove(ids.Name())
	_, err = io.WriteString(ids, strings.Join(plan.Tests, "\n")+"\n")
	if err := errors.Join(err, ids.Close()); err != nil {
		return err
	}
	command := plan.Report.Rerun
	if plan.WholeJob {
		command = plan.Report.Whole
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Env = append(os.Environ(), "MQ_TEST_IDS_FILE="+ids.Name())
	err = cmd.Run()
	var exit *exec.ExitError
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil && !errors.As(err, &exit) {
		return err
	}
	slot := core.Slot{Index: index, Commit: commit, Results: make(map[string]core.TestResult)}
	if plan.WholeJob {
		result := core.TestPass
		if err != nil {
			result = core.TestFail
		}
		slot.Results[plan.Tests[0]] = result
	} else {
		results, _, err := readJUnit(plan.Report.JUnit, plan.Report.ID)
		if err != nil {
			return err
		}
		for _, id := range plan.Tests {
			switch results[id] {
			case junit.Pass:
				slot.Results[id] = core.TestPass
			case junit.Fail:
				slot.Results[id] = core.TestFail
			default:
				slot.Results[id] = core.TestAbsent
			}
		}
	}
	return putJSON(ctx, s, prefix+"slot-"+strconv.Itoa(index)+".json", slot)
}

func writeVerdict(ctx context.Context, s store.Store, prefix string, plan *replayPlan) error {
	slots := make([]*core.Slot, len(plan.Commits))
	for i, commit := range plan.Commits {
		slot, err := getJSON[core.Slot](ctx, s, prefix+"slot-"+strconv.Itoa(i)+".json")
		if err != nil {
			return err
		}
		if slot != nil && slot.Index == i && slot.Commit == commit {
			slots[i] = slot
		}
	}
	return putJSON(ctx, s, prefix+"verdict.json", core.Judge(plan.Tests, slots))
}
