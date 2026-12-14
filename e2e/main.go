// Command e2e drives mq against a real GitHub repository, the sandbox, and checks each
// scenario's outcome there. It rewrites the sandbox: main becomes a new root commit, and every
// other branch, open pull request and the queue's issue are removed. Point it only at a
// repository that exists for this.
//
//	go run ./e2e --repo owner/sandbox --binary ./mq-linux-amd64 --runs-on ubuntu-latest \
//	  --store-url s3://bucket/mq-e2e --store-region us-east-1
//
// The token comes from MQ_E2E_TOKEN: a GitHub App installation token for the sandbox that may
// write contents, workflows, pull requests, issues and actions. The sandbox needs four Actions
// secrets, named by the --*-secret flags: the App's id and private key, which its tick workflow
// mints a push token from, and the store's access key pair.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
)

type options struct {
	settings  sandboxSettings // Method is set per mode
	binary    string
	caBundle  string
	methods   []string
	scenarios []scenario
	timeout   time.Duration
	poll      time.Duration
}

func parseOptions(args []string, getenv func(string) string) (options, error) {
	var o options
	flags := flag.NewFlagSet("e2e", flag.ContinueOnError)
	flags.StringVar(&o.settings.Repository, "repo", "", "the sandbox repository, owner/name; it is rewritten")
	flags.StringVar(&o.binary, "binary", "", "path of the linux mq binary under test, for the sandbox's runners")
	flags.StringVar(&o.settings.RunsOn, "runs-on", "", "runner label for every sandbox job")
	storeURL := flags.String("store-url", "", "s3://bucket/prefix; each run writes under <prefix>/<run id>")
	flags.StringVar(&o.settings.Store.Region, "store-region", "us-east-1", "store region")
	flags.StringVar(&o.settings.Store.Endpoint, "store-endpoint", "", "S3 endpoint URL, for a store other than AWS")
	flags.BoolVar(&o.settings.Store.PathStyle, "store-path-style", false, "address the bucket in the path")
	flags.StringVar(&o.caBundle, "ca-bundle", "", "CA bundle for the store endpoint, copied into the sandbox tree")
	method := flags.String("method", "both", "squash, merge or both")
	names := flags.String("scenarios", "all", "comma-separated scenarios, or all")
	flags.DurationVar(&o.timeout, "timeout", 25*time.Minute, "deadline for each scenario")
	flags.DurationVar(&o.poll, "poll", 10*time.Second, "interval between checks of the sandbox")
	runID := flags.String("run-id", defaultRunID(getenv), "names this run's store prefix")
	flags.StringVar(&o.settings.Secrets.AppID, "app-id-secret", "MQ_APP_ID", "sandbox secret holding the GitHub App id")
	flags.StringVar(&o.settings.Secrets.AppKey, "app-key-secret", "MQ_APP_PRIVATE_KEY", "sandbox secret holding the App's private key")
	flags.StringVar(&o.settings.Secrets.S3KeyID, "s3-key-id-secret", "MQ_S3_ACCESS_KEY_ID", "sandbox secret holding the store's access key id")
	flags.StringVar(&o.settings.Secrets.S3SecretKey, "s3-secret-key-secret", "MQ_S3_SECRET_ACCESS_KEY", "sandbox secret holding the store's secret key")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if flags.NArg() != 0 {
		return o, fmt.Errorf("unexpected arguments %q", flags.Args())
	}
	if o.binary == "" || *storeURL == "" {
		return o, errors.New("--binary and --store-url are required")
	}
	if strings.ContainsAny(*runID, "/ ") || *runID == "" {
		return o, fmt.Errorf("--run-id %q must be one path segment", *runID)
	}
	o.settings.Store.URL = strings.TrimRight(*storeURL, "/") + "/" + *runID

	switch *method {
	case "both":
		o.methods = []string{"squash", "merge"}
	case "squash", "merge":
		o.methods = []string{*method}
	default:
		return o, fmt.Errorf("--method must be squash, merge or both")
	}
	if *names == "all" {
		o.scenarios = scenarios
	} else {
		for _, name := range strings.Split(*names, ",") {
			i := slices.IndexFunc(scenarios, func(s scenario) bool { return s.name == strings.TrimSpace(name) })
			if i < 0 {
				return o, fmt.Errorf("unknown scenario %q", name)
			}
			o.scenarios = append(o.scenarios, scenarios[i])
		}
	}
	o.settings.Method = o.methods[0]
	return o, o.settings.validate()
}

func defaultRunID(getenv func(string) string) string {
	if id := getenv("GITHUB_RUN_ID"); id != "" {
		return "e2e-" + id + "-" + getenv("GITHUB_RUN_ATTEMPT")
	}
	return fmt.Sprintf("e2e-local-%d", time.Now().Unix())
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		os.Exit(1)
	}
}

type outcome struct {
	method, scenario string
	err              error
	took             time.Duration
}

func run(ctx context.Context, args []string, getenv func(string) string, log io.Writer) error {
	o, err := parseOptions(args, getenv)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(getenv("MQ_E2E_TOKEN"))
	if token == "" {
		return errors.New("MQ_E2E_TOKEN is required")
	}
	binary, err := os.ReadFile(o.binary)
	if err != nil {
		return err
	}
	if o.caBundle != "" {
		if o.settings.CABundle, err = os.ReadFile(o.caBundle); err != nil {
			return err
		}
	}
	r, err := newRepo(o.settings.Repository, token, log)
	if err != nil {
		return err
	}
	if err := r.preflight(ctx, o.settings.Secrets); err != nil {
		return err
	}
	r.logf("store prefix %s", o.settings.Store.URL)

	var results []outcome
	for _, method := range o.methods {
		settings := o.settings
		settings.Method = method
		tree, err := render(settings, binary)
		if err != nil {
			return err
		}
		fresh := false
		for _, sc := range o.scenarios {
			if ctx.Err() != nil {
				break
			}
			if sc.squashOnly && method != "squash" {
				continue
			}
			start := time.Now()
			if !fresh {
				r.logf("=== %s: resetting the sandbox", method)
				if err := resetAndSettle(ctx, r, tree, o); err != nil {
					results = append(results, outcome{method, sc.name, fmt.Errorf("reset: %w", err), time.Since(start)})
					continue
				}
			}
			r.logf("=== %s/%s", method, sc.name)
			s := &scenarioRun{r: r, method: method, name: sc.name, poll: o.poll}
			sctx, cancel := context.WithTimeout(ctx, o.timeout)
			err := sc.run(sctx, s)
			cancel()
			// A failed scenario can leave a batch in flight, so the next one starts from a reset.
			fresh = err == nil
			if err != nil {
				r.logf("FAIL %s/%s: %v", method, sc.name, err)
				diagnoseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
				s.diagnose(diagnoseCtx)
				cancel()
			} else {
				r.logf("PASS %s/%s", method, sc.name)
			}
			results = append(results, outcome{method, sc.name, err, time.Since(start)})
		}
	}

	failed := 0
	fmt.Fprintln(log, "\nresults:")
	for _, res := range results {
		verdict := "pass"
		if res.err != nil {
			verdict = "FAIL: " + res.err.Error()
			failed++
		}
		fmt.Fprintf(log, "  %-7s %-11s %6s  %s\n", res.method, res.scenario, res.took.Round(time.Second), verdict)
	}
	want := 0
	for _, method := range o.methods {
		for _, sc := range o.scenarios {
			if !sc.squashOnly || method == "squash" {
				want++
			}
		}
	}
	if len(results) != want {
		return fmt.Errorf("%d of %d scenarios ran", len(results), want)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d scenarios failed", failed, len(results))
	}
	return nil
}

// resetAndSettle resets the sandbox, then waits for CI on the new main to pass and for the
// ticks it started to finish, so a scenario starts from an idle queue and a green main.
func resetAndSettle(ctx context.Context, r *repo, tree map[string]file, o options) error {
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	root, err := r.reset(ctx, tree)
	if err != nil {
		return err
	}
	s := &scenarioRun{r: r, name: "reset", poll: o.poll}
	err = s.until(ctx, "CI passes on the new main", func(ctx context.Context) (bool, string, error) {
		runs, err := r.ciRuns(ctx, root)
		if err != nil {
			return false, "", err
		}
		for _, run := range runs {
			if run.GetStatus() != "completed" {
				continue
			}
			if run.GetConclusion() != "success" {
				return false, "", fmt.Errorf("CI on the new main concluded %s: %s", run.GetConclusion(), run.GetHTMLURL())
			}
			return true, "", nil
		}
		return false, "CI on main not finished", nil
	})
	if err != nil {
		return err
	}
	return s.until(ctx, "no tick in flight", func(ctx context.Context) (bool, string, error) {
		idle, err := r.ticksIdle(ctx)
		return idle, "a tick is queued or running", err
	})
}
