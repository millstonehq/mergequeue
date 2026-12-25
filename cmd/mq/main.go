// Command mq tests labeled pull requests in batches and fast-forwards main to the commit that
// passed. See DESIGN.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/ci/actions"
	"github.com/millstonehq/mergequeue/internal/ci/gitlabci"
	"github.com/millstonehq/mergequeue/internal/config"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/forge/github"
	"github.com/millstonehq/mergequeue/internal/forge/gitlab"
	"github.com/millstonehq/mergequeue/internal/machine"
	"github.com/millstonehq/mergequeue/internal/replay"
	"github.com/millstonehq/mergequeue/internal/store"
	"github.com/millstonehq/mergequeue/internal/store/s3"
	"github.com/millstonehq/mergequeue/internal/tick"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `usage: mq <command>

  tick [--loop [--job-timeout 12m] [--job-started unix-seconds]]
                                      read the forge and queue state, take one action;
                                      with --loop, until the queue is idle
  report --start --job name --rerun command
  report --job name --whole command [--junit glob [--rerun command] [--test-id convention]]
                                      upload a required job's JUnit and rerun commands
  plan                                write the replay plan (reads MQ_HEAD, MQ_COMMITS, MQ_JOBS)
  slot <entry>                        rerun one planned job at one commit (reads MQ_HEAD)
  lint                                check the CI configuration mq needs
  version                             print the version

--test-id: classname (classname::name, the default), file (file::name) or id (the testcase
id attribute). When the classname or file is absent, the id is the name.

tick needs MQ_FORGE_TOKEN and MQ_PUSH_TOKEN. Store credentials come from the AWS chain.
`

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Getenv); err != nil {
		fmt.Fprintln(os.Stderr, "mq:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		_, err := io.WriteString(stdout, usage)
		return err
	}
	switch args[0] {
	case "version":
		_, err := fmt.Fprintln(stdout, version)
		return err
	case "tick", "report", "plan", "slot", "lint":
	default:
		return fmt.Errorf("unknown command %q; run mq help", args[0])
	}

	cfg, err := config.Load("mergequeue.toml")
	if err != nil {
		return err
	}
	if args[0] == "lint" {
		return runLint(ctx, args[1:], stdout, cfg, getenv)
	}
	s, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	switch args[0] {
	case "report":
		return replay.Report(ctx, s, args[1:])
	case "plan":
		return replay.Plan(ctx, s, args[1:], stdout)
	case "slot":
		return replay.Slot(ctx, s, args[1:])
	}

	var gitDir string
	if cfg.Forge == "gitlab" {
		gitDir, err = os.MkdirTemp("", "mq-gitlab-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(gitDir)
	}
	q, err := openQueue(cfg, s, getenv, stdout, gitDir)
	if err != nil {
		return err
	}
	return runTicks(ctx, args[1:], stderr, q, q.CI.Redispatch, time.Now, sleepContext)
}

func openQueue(cfg config.Config, s store.Store, getenv func(string) string, log io.Writer, gitDir string) (tick.Queue, error) {
	token, push := strings.TrimSpace(getenv("MQ_FORGE_TOKEN")), strings.TrimSpace(getenv("MQ_PUSH_TOKEN"))
	if token == "" || push == "" {
		return tick.Queue{}, errors.New("MQ_FORGE_TOKEN and MQ_PUSH_TOKEN are both required; the push token must be able to start workflows")
	}
	q := tick.Queue{
		Config: cfg.Machine, Method: cfg.MergeMethod, Ignore: cfg.IgnoreSet, Version: version, Log: log,
		OrderReplayJobs: func(ctx context.Context, failed []ci.Job) ([]ci.Job, error) {
			return replay.OrderJobs(ctx, s, failed)
		},
		ReadSlots: func(ctx context.Context, head string) ([]machine.JobResults, error) {
			return replay.ReadSlots(ctx, s, head)
		},
	}
	var err error
	if cfg.Forge == "gitlab" {
		q.Forge, err = gitlab.New(gitlab.Config{
			BaseURL: cfg.BaseURL, Project: cfg.Repository, BaseBranch: cfg.BaseBranch, Label: cfg.Label,
			RequiredJobs: cfg.Admission.RequiredChecks, MinApprovals: cfg.Admission.MinApprovals,
			Token: token, PushToken: push, Dir: gitDir,
		})
		if err != nil {
			return tick.Queue{}, err
		}
		q.CI, err = gitlabci.New(gitlabci.Config{
			BaseURL: cfg.BaseURL, Project: cfg.Repository, BaseBranch: cfg.BaseBranch, Required: cfg.CI.Required,
			ReplayMarker: cfg.CI.Replay, TickMarker: cfg.CI.Tick, TickProject: cfg.CI.TickProject, TickRef: cfg.CI.TickRef, Token: token,
		})
	} else {
		q.Forge, err = github.New(github.ForgeConfig{
			Repository: cfg.Repository, BaseBranch: cfg.BaseBranch, Label: cfg.Label,
			RequiredChecks: cfg.Admission.RequiredChecks, Token: token, PushToken: push,
		})
		if err != nil {
			return tick.Queue{}, err
		}
		// Workflow dispatch uses the workflow's own token. Only a push requires the push token.
		q.CI, err = actions.New(actions.Config{
			Repository: cfg.Repository, BaseBranch: cfg.BaseBranch, Required: cfg.CI.Required,
			ReplayWorkflow: cfg.CI.Replay, TickWorkflow: cfg.CI.Tick, Token: token,
		})
	}
	if err != nil {
		return tick.Queue{}, err
	}
	if cfg.Machine.LandViaAPI {
		q.Merger = q.Forge.(forge.MemberMerger)
	}
	return q, nil
}

func openStore(ctx context.Context, cfg config.Config) (store.Store, error) {
	u, err := url.Parse(cfg.Store.URL)
	if err != nil {
		return nil, err
	}
	pathStyle := cfg.Store.Endpoint != ""
	if cfg.Store.PathStyle != nil {
		pathStyle = *cfg.Store.PathStyle
	}
	return s3.Open(ctx, u.Host, u.Path, cfg.Store.Region, cfg.Store.Endpoint, pathStyle)
}
