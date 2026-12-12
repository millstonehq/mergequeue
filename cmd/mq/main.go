// Command mq is a batching merge queue for GitHub and GitLab. See DESIGN.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/millstonehq/mergequeue/internal/ci/actions"
	"github.com/millstonehq/mergequeue/internal/config"
	"github.com/millstonehq/mergequeue/internal/core"
	"github.com/millstonehq/mergequeue/internal/forge/github"
	"github.com/millstonehq/mergequeue/internal/junit"
	"github.com/millstonehq/mergequeue/internal/store"
	"github.com/millstonehq/mergequeue/internal/store/dir"
	"github.com/millstonehq/mergequeue/internal/store/s3"
	"github.com/millstonehq/mergequeue/internal/tick"
)

const usage = `usage: mq <command>

  tick [--loop] observe, decide and act, or continue while the queue has work
  report        upload a test job's JUnit and rerun commands
  plan          write the replay plan for a failed batch run
  slot <k>      rerun the planned tests at one batch commit
  verdict       judge the slot results
  status --json print queue depth and the last decision time

report options:
  --job, --junit, --rerun, --whole
  --test-id classname   classname::name (default)
  --test-id file        file::name
  --test-id id          testcase id attribute
When the classname or file prefix is absent, the id is name.
slot and verdict read the batch key from MQ_BATCH_KEY.
`

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type connector func(config.Config, store.Store) (tick.Queue, error)

func run(ctx context.Context, args []string, stdout io.Writer, connect connector) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		_, err := io.WriteString(stdout, usage)
		return err
	}
	command := args[0]
	cfg, err := config.Load("mergequeue.toml")
	if err != nil {
		return err
	}
	s, closeStore, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeStore()

	switch command {
	case "report":
		return report(ctx, s, args[1:])
	case "slot", "verdict":
		key := os.Getenv("MQ_BATCH_KEY")
		if key == "" || strings.ContainsAny(key, "/\\") || key == "." || key == ".." {
			return errors.New("MQ_BATCH_KEY must identify the batch")
		}
		prefix := store.RunPrefix + key + "/"
		plan, err := getJSON[replayPlan](ctx, s, prefix+"plan.json")
		if err != nil {
			return err
		}
		if plan == nil {
			return errors.New("replay plan is missing")
		}
		if command == "verdict" {
			if len(args) != 1 {
				return errors.New("usage: mq verdict")
			}
			return writeVerdict(ctx, s, prefix, plan)
		}
		if len(args) != 2 {
			return errors.New("usage: mq slot <k>")
		}
		index, err := strconv.Atoi(args[1])
		if err != nil {
			return errors.New("slot index must be an integer")
		}
		if index >= 0 && index < len(plan.Commits) && plan.WholeJob && plan.WorkflowRef != "" {
			if len(plan.Tests) != 1 || plan.JobName == "" {
				return errors.New("invalid whole-job replay plan")
			}
			token := os.Getenv("MQ_FORGE_TOKEN")
			if token == "" {
				return errors.New("MQ_FORGE_TOKEN is required for GitHub slot replay")
			}
			adapter, err := actions.New(actions.Config{Config: github.Config{Repository: cfg.Repository, Token: token, PushToken: os.Getenv("MQ_PUSH_TOKEN")}})
			if err != nil {
				return err
			}
			// Reserve time for cleanup before the CI job is terminated.
			slotCtx, cancel := context.WithTimeout(ctx, cfg.Core.JobTimeout*4/5)
			defer cancel()
			commit := plan.Commits[index]
			result, err := adapter.ReplaySlot(slotCtx, key, index, commit, plan.WorkflowRef, plan.JobName)
			if err != nil || result == "" {
				return err
			}
			slot := core.Slot{Index: index, Commit: commit, Results: map[string]core.TestResult{plan.Tests[0]: result}}
			return putJSON(ctx, s, prefix+"slot-"+strconv.Itoa(index)+".json", slot)
		}
		return writeSlot(ctx, s, prefix, plan, index)
	case "tick", "plan", "status":
		if connect == nil {
			connect = func(cfg config.Config, s store.Store) (tick.Queue, error) {
				return openQueue(cfg, s, github.Config{Token: os.Getenv("MQ_FORGE_TOKEN"), PushToken: os.Getenv("MQ_PUSH_TOKEN")})
			}
		}
		q, err := connect(cfg, s)
		if err != nil {
			return err
		}
		switch command {
		case "tick":
			return runTicks(ctx, args[1:], stdout, q, cfg, time.Now, sleepContext)
		case "status":
			if len(args) != 2 || args[1] != "--json" {
				return errors.New("usage: mq status --json")
			}
			status, err := q.Status(ctx)
			if err != nil {
				return err
			}
			return json.NewEncoder(stdout).Encode(status)
		case "plan":
			if len(args) != 1 {
				return errors.New("usage: mq plan")
			}
			return planBatch(ctx, q)
		}
	}
	return fmt.Errorf("unknown mq command %q", command)
}

func openQueue(cfg config.Config, s store.Store, api github.Config) (tick.Queue, error) {
	if cfg.Forge != "github" {
		return tick.Queue{}, fmt.Errorf("forge %q is not implemented", cfg.Forge)
	}
	if strings.TrimSpace(api.Token) == "" {
		return tick.Queue{}, errors.New("MQ_FORGE_TOKEN is required for GitHub")
	}
	api.Repository = cfg.Repository
	f, err := github.New(github.ForgeConfig{
		Config: api, BaseBranch: cfg.BaseBranch, Label: cfg.Label,
		RequiredChecks: cfg.Admission.RequiredChecks,
	})
	if err != nil {
		return tick.Queue{}, err
	}
	c, err := actions.New(actions.Config{
		Config: api, BatchWorkflows: cfg.CI.Batch, ReplayWorkflow: cfg.CI.Replay,
		TickWorkflow: cfg.CI.Tick, BaseBranch: cfg.BaseBranch,
	})
	if err != nil {
		return tick.Queue{}, err
	}
	return tick.Queue{
		Forge: f, CI: c, Store: s, Config: cfg.Core,
		BaseDriftPaths: cfg.BaseDriftPaths,
	}, nil
}

func planBatch(ctx context.Context, q tick.Queue) error {
	batch, err := q.Forge.OpenBatch(ctx)
	if err != nil {
		return err
	}
	if batch == nil {
		return errors.New("no open batch")
	}
	if key := os.Getenv("MQ_BATCH_KEY"); key != "" && key != batch.Key {
		return errors.New("open batch does not match MQ_BATCH_KEY")
	}
	run, err := q.CI.BatchRun(ctx, batch)
	if err != nil {
		return err
	}
	if run == nil || run.State != core.RunDone || run.Passed || run.RerunsPending {
		return errors.New("batch has no completed failed run")
	}
	jobs, err := q.CI.Jobs(ctx, run)
	if err != nil {
		return err
	}
	return writePlan(ctx, q.Store, batch, jobs)
}

func openStore(ctx context.Context, cfg config.Config) (store.Store, func(), error) {
	u, err := url.Parse(cfg.Store.URL)
	if err != nil {
		return nil, nil, err
	}
	if u.Scheme == "file" {
		s, err := dir.Open(u.Path)
		if err != nil {
			return nil, nil, err
		}
		return s, func() { _ = s.Close() }, nil
	}
	pathStyle := cfg.Store.Endpoint != ""
	if cfg.Store.PathStyle != nil {
		pathStyle = *cfg.Store.PathStyle
	}
	s, err := s3.Open(ctx, u.Host, u.Path, cfg.Store.Region, cfg.Store.Endpoint, pathStyle)
	return s, func() {}, err
}

func report(ctx context.Context, s store.Store, args []string) error {
	flags := flag.NewFlagSet("report", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	job := flags.String("job", "", "CI job name")
	pattern := flags.String("junit", "", "JUnit path or glob")
	rerun := flags.String("rerun", "", "command reading MQ_TEST_IDS_FILE")
	whole := flags.String("whole", "", "whole-job command")
	id := flags.String("test-id", string(junit.Classname), "classname, file or id")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("usage: mq report --job name --whole command [--junit glob --rerun command [--test-id convention]]")
	}

	run := os.Getenv("GITHUB_RUN_ID")
	attemptText := os.Getenv("GITHUB_RUN_ATTEMPT")
	if run == "" {
		run = os.Getenv("CI_PIPELINE_ID")
		retries := os.Getenv("CI_JOB_RETRY")
		if retries == "" {
			retries = "0"
		}
		count, err := strconv.Atoi(retries)
		if err != nil || count < 0 {
			return errors.New("invalid CI_JOB_RETRY")
		}
		attemptText = strconv.Itoa(count + 1)
	}
	attempt, err := strconv.Atoi(attemptText)
	if err != nil {
		return errors.New("invalid CI run attempt")
	}
	prefix, err := reportPrefix(run, attempt, *job)
	if err != nil {
		return err
	}
	return uploadReport(ctx, s, prefix, reportRecord{Rerun: *rerun, Whole: *whole, JUnit: *pattern, ID: junit.Convention(*id)})
}
