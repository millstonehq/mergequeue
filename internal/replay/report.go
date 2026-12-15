// Package replay holds the commands a CI job runs for the merge queue (mq report, mq plan,
// mq slot) and the reader the tick uses to collect the replay's results. See DESIGN.md,
// sections Replay and Test-result contract.
package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/millstonehq/mergequeue/internal/junit"
	"github.com/millstonehq/mergequeue/internal/store"
)

type startReport struct {
	Rerun string `json:"rerun"`
}

// report is report.json under a job's report prefix.
type report struct {
	Rerun string           `json:"rerun,omitempty"` // empty: the job's tests are rerun only as a whole
	Whole string           `json:"whole"`
	JUnit string           `json:"junit,omitempty"`
	ID    junit.Convention `json:"test_id,omitempty"`
	Files int              `json:"files"` // JUnit documents stored as 0.xml ... <Files-1>.xml
}

// Report is `mq report`: it uploads a job's JUnit files and its rerun and whole-job
// commands to reports/<run>/<attempt>/<job>/.
func Report(ctx context.Context, s store.Store, args []string) error {
	flags := flag.NewFlagSet("report", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	start := flags.Bool("start", false, "record the whole-job rerun command before work begins")
	job := flags.String("job", "", "CI job name")
	pattern := flags.String("junit", "", "JUnit path or glob")
	rerun := flags.String("rerun", "", "command reading MQ_TEST_IDS_FILE")
	whole := flags.String("whole", "", "whole-job command")
	id := flags.String("test-id", string(junit.Classname), "classname, file or id")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("usage: mq report --start --job name --rerun command or mq report --job name --whole command [--junit glob [--rerun command] [--test-id convention]]")
	}
	run := os.Getenv("GITHUB_RUN_ID")
	attempt, err := strconv.Atoi(os.Getenv("GITHUB_RUN_ATTEMPT"))
	if run == "" {
		run = os.Getenv("CI_PIPELINE_ID")
		if run == "" {
			return errors.New("mq report needs GITHUB_RUN_ID and GITHUB_RUN_ATTEMPT or CI_PIPELINE_ID and CI_JOB_RETRY_COUNT")
		}
		// GitLab numbers retries from zero. Reports count the first execution as attempt one.
		attempt, err = strconv.Atoi(os.Getenv("CI_JOB_RETRY_COUNT"))
		if err != nil || attempt < 0 {
			return errors.New("mq report needs a non-negative CI_JOB_RETRY_COUNT")
		}
		attempt++
	} else if err != nil {
		return errors.New("mq report needs GITHUB_RUN_ATTEMPT")
	}
	prefix, err := reportPrefix(run, attempt, *job)
	if err != nil {
		return err
	}
	if *start {
		if *rerun == "" || *whole != "" || *pattern != "" {
			return errors.New("mq report --start requires --rerun and accepts no --whole or --junit")
		}
		return putJSON(ctx, s, prefix+"start.json", startReport{Rerun: *rerun})
	}
	return upload(ctx, s, prefix, report{Rerun: *rerun, Whole: *whole, JUnit: *pattern, ID: junit.Convention(*id)})
}

func upload(ctx context.Context, s store.Store, prefix string, r report) error {
	if r.Whole == "" {
		return errors.New("report requires a whole-job command")
	}
	if r.JUnit == "" {
		if r.Rerun != "" {
			return errors.New("--rerun requires --junit: rerun results are read from JUnit")
		}
		r.ID = ""
		return putJSON(ctx, s, prefix+"report.json", r)
	}
	if !r.ID.Valid() {
		return errors.New("unknown --test-id convention")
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
			return nil, nil, fmt.Errorf("%s: %w", file, err)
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

// junitFiles expands pattern; a "**" segment matches zero or more directories.
func junitFiles(pattern string) ([]string, error) {
	if !strings.Contains(pattern, "**") {
		return filepath.Glob(pattern)
	}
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

func putJSON(ctx context.Context, s store.Store, key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.Put(ctx, key, data)
}

// getJSON returns nil for a missing key.
func getJSON[T any](ctx context.Context, s store.Store, key string) (*T, error) {
	data, ok, err := s.Get(ctx, key)
	if err != nil || !ok {
		return nil, err
	}
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, fmt.Errorf("invalid JSON at %s: %w", key, err)
	}
	return &value, nil
}
