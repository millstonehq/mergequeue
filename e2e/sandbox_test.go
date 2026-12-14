package main

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"

	"github.com/millstonehq/mergequeue/internal/config"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/junit"
)

func testSettings(method string, ca []byte) sandboxSettings {
	return sandboxSettings{
		Repository: "owner/sandbox",
		Method:     method,
		RunsOn:     "runner-label",
		Store: storeSettings{
			URL: "s3://bucket/prefix/e2e-1-1", Region: "us-east-1",
			Endpoint: "https://s3.example.test:7070", PathStyle: true,
		},
		Secrets:  secretNames{AppID: "APP_ID", AppKey: "APP_KEY", S3KeyID: "S3_ID", S3SecretKey: "S3_SECRET"},
		CABundle: ca,
	}
}

// renderings is every combination the driver renders: both methods, with and without a CA.
func renderings(t *testing.T) map[string]map[string]file {
	t.Helper()
	out := map[string]map[string]file{}
	for _, method := range []string{"squash", "merge"} {
		for _, ca := range [][]byte{nil, []byte("-----BEGIN CERTIFICATE-----\n")} {
			tree, err := render(testSettings(method, ca), []byte("binary"))
			if err != nil {
				t.Fatalf("render %s: %v", method, err)
			}
			out[method+map[bool]string{true: "+ca", false: ""}[ca != nil]] = tree
		}
	}
	return out
}

func workflow(t *testing.T, tree map[string]file, name string) map[string]any {
	t.Helper()
	f, ok := tree[".github/workflows/"+name]
	if !ok {
		t.Fatalf("the tree has no %s", name)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(f.Content, &doc); err != nil {
		t.Fatalf("%s is not YAML: %v\n%s", name, err, f.Content)
	}
	return doc
}

// at walks keys through nested maps.
func at(t *testing.T, doc any, keys ...string) any {
	t.Helper()
	for _, k := range keys {
		m, ok := doc.(map[string]any)
		if !ok {
			t.Fatalf("%v: not a map at %q", keys, k)
		}
		if doc, ok = m[k]; !ok {
			t.Fatalf("%v: no key %q", keys, k)
		}
	}
	return doc
}

func jobs(t *testing.T, doc map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for name, job := range at(t, doc, "jobs").(map[string]any) {
		out[name] = job.(map[string]any)
	}
	return out
}

func steps(t *testing.T, job map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, s := range job["steps"].([]any) {
		out = append(out, s.(map[string]any))
	}
	return out
}

var inputInScript = regexp.MustCompile(`\$\{\{[^}]*inputs\.`)

func TestWorkflows(t *testing.T) {
	for variant, tree := range renderings(t) {
		t.Run(variant, func(t *testing.T) {
			names := []string{"pr.yml", "ci.yml", "mq-tick.yml", "mq-replay.yml"}
			var found []string
			for p := range tree {
				if dir, name := filepath.Split(p); dir == ".github/workflows/" {
					found = append(found, name)
				}
			}
			if slices.Sort(found); !slices.Equal(found, []string{"ci.yml", "mq-replay.yml", "mq-tick.yml", "pr.yml"}) {
				t.Fatalf("workflows %v", found)
			}
			secrets := regexp.MustCompile(`secrets\.([A-Za-z0-9_]+)`)
			for _, name := range names {
				doc := workflow(t, tree, name)
				for id, job := range jobs(t, doc) {
					if job["runs-on"] != "runner-label" {
						t.Errorf("%s job %s runs on %v", name, id, job["runs-on"])
					}
					for _, step := range steps(t, job) {
						if script, ok := step["run"].(string); ok && inputInScript.MatchString(script) {
							t.Errorf("%s job %s interpolates an input into its script: %s", name, id, script)
						}
					}
				}
				for _, m := range secrets.FindAllStringSubmatch(string(tree[".github/workflows/"+name].Content), -1) {
					if !slices.Contains([]string{"APP_ID", "APP_KEY", "S3_ID", "S3_SECRET"}, m[1]) {
						t.Errorf("%s reads secret %s, which is not one of the configured names", name, m[1])
					}
				}
				usesCA := strings.Contains(string(tree[".github/workflows/"+name].Content), "AWS_CA_BUNDLE")
				if want := strings.HasSuffix(variant, "+ca") && name != "pr.yml"; usesCA != want {
					t.Errorf("%s sets AWS_CA_BUNDLE: %v, want %v", name, usesCA, want)
				}
			}

			pr := workflow(t, tree, "pr.yml")
			if pr["name"] != prCheck || jobs(t, pr)["checks"]["name"] != prCheck {
				t.Errorf("pr.yml workflow and job must both be named %q", prCheck)
			}
			if !reflect.DeepEqual(keys(t, at(t, pr, "on")), []string{"pull_request"}) {
				t.Errorf("pr.yml runs on %v", at(t, pr, "on"))
			}

			ci := workflow(t, tree, "ci.yml")
			if ci["name"] != ciWorkflow {
				t.Errorf("ci.yml is named %v", ci["name"])
			}
			if got := keys(t, at(t, ci, "on")); !slices.Equal(got, []string{"push"}) {
				t.Errorf("ci.yml triggers %v, want only push", got)
			}
			if got := keys(t, at(t, ci, "on", "push")); !slices.Equal(got, []string{"branches"}) {
				t.Errorf("ci.yml push filter %v, want only branches", got)
			}
			if branches := at(t, ci, "on", "push", "branches"); !reflect.DeepEqual(branches, []any{"main", "mq/batch-*"}) {
				t.Errorf("ci.yml push branches %v, want exactly main and mq/batch-*", branches)
			}
			ciJobs := jobs(t, ci)
			if len(ciJobs) != 1 || ciJobs["tests"]["name"] != ciJob {
				t.Fatalf("ci.yml must have one job named %q: %v", ciJob, ciJobs)
			}
			report := steps(t, ciJobs["tests"])
			last := report[len(report)-1]
			if last["if"] != "always()" {
				t.Errorf("the report step runs if %v, want always()", last["if"])
			}
			wantReport := "bin/mq report --job '" + ciJob + "' --whole 'tests/run.sh' --junit 'reports/*.xml' --rerun 'tests/run.sh'"
			if last["run"] != wantReport {
				t.Errorf("report step runs %q, want %q", last["run"], wantReport)
			}

			tick := workflow(t, tree, "mq-tick.yml")
			if _, ok := tick["concurrency"]; ok {
				t.Error("mq-tick.yml must hold its concurrency group at the job level")
			}
			tickJob := jobs(t, tick)["tick"]
			if group := at(t, tickJob, "concurrency", "group"); group == "" {
				t.Error("mq-tick.yml has an empty concurrency group")
			}
			if cancel := at(t, tickJob, "concurrency", "cancel-in-progress"); cancel != false {
				t.Errorf("mq-tick.yml cancel-in-progress is %v, want false", cancel)
			}
			if got := at(t, tick, "on", "workflow_run", "workflows"); !reflect.DeepEqual(got, []any{prCheck}) {
				t.Errorf("mq-tick.yml starts after %v, want %q", got, prCheck)
			}
			if got := at(t, tick, "on", "push", "branches"); !reflect.DeepEqual(got, []any{"main"}) {
				t.Errorf("mq-tick.yml push branches %v", got)
			}
			at(t, tick, "on", "workflow_dispatch")
			perms := map[string]any{"actions": "write", "checks": "read", "contents": "read", "issues": "write", "pull-requests": "write", "statuses": "write"}
			if !reflect.DeepEqual(tickJob["permissions"], perms) {
				t.Errorf("tick permissions %v, want %v", tickJob["permissions"], perms)
			}
			tickSteps := steps(t, tickJob)
			if run := tickSteps[len(tickSteps)-1]["run"]; run != "bin/mq tick --loop --job-timeout 12m" {
				t.Errorf("tick runs %v", run)
			}
			if timeout := tickJob["timeout-minutes"]; timeout != 12 {
				t.Errorf("tick job timeout %v, want the --job-timeout of 12", timeout)
			}
			env := at(t, tickSteps[len(tickSteps)-1], "env").(map[string]any)
			if env["MQ_FORGE_TOKEN"] != "${{ github.token }}" || env["MQ_PUSH_TOKEN"] != "${{ steps.app.outputs.token }}" {
				t.Errorf("tick tokens %v", env)
			}
			// The push token carries exactly what the README's setup asks of the App: commits and
			// refs, including workflow files. Reads, comments, labels and dispatches use the forge token.
			app := at(t, tickSteps[1], "with").(map[string]any)
			var pushPerms []string
			for k, v := range app {
				if strings.HasPrefix(k, "permission-") {
					pushPerms = append(pushPerms, fmt.Sprintf("%s=%v", k, v))
				}
			}
			if slices.Sort(pushPerms); !slices.Equal(pushPerms, []string{"permission-contents=write", "permission-workflows=write"}) {
				t.Errorf("push token permissions %v, want contents and workflows write only", pushPerms)
			}

			replay := workflow(t, tree, "mq-replay.yml")
			if replay["run-name"] != "mq replay ${{ inputs.head }}" {
				t.Errorf("mq-replay.yml run-name %q", replay["run-name"])
			}
			inputs := keys(t, at(t, replay, "on", "workflow_dispatch", "inputs"))
			if !slices.Equal(inputs, []string{"commits", "head", "jobs", "key"}) {
				t.Errorf("mq-replay.yml inputs %v", inputs)
			}
			replayJobs := jobs(t, replay)
			if got := at(t, replayJobs["slot"], "strategy", "matrix", "slot"); got != "${{ fromJSON(needs.plan.outputs.slots) }}" {
				t.Errorf("slot matrix %v", got)
			}
			slotSteps := steps(t, replayJobs["slot"])
			if depth := at(t, slotSteps[0], "with", "fetch-depth"); depth != 0 {
				t.Errorf("slot checkout fetch-depth %v, want 0", depth)
			}
			if run := slotSteps[len(slotSteps)-1]["run"]; run != `"$RUNNER_TEMP/mq" slot "$MQ_SLOT"` {
				t.Errorf("slot runs %v, want the copied mq", run)
			}
			planSteps := steps(t, replayJobs["plan"])
			planEnv := at(t, planSteps[len(planSteps)-1], "env").(map[string]any)
			for k, v := range map[string]string{"MQ_HEAD": "inputs.head", "MQ_COMMITS": "inputs.commits", "MQ_JOBS": "inputs.jobs"} {
				if planEnv[k] != "${{ "+v+" }}" {
					t.Errorf("plan %s = %v", k, planEnv[k])
				}
			}
		})
	}
}

func TestTree(t *testing.T) {
	for variant, tree := range renderings(t) {
		if tree[binaryPath].Mode != modeExecuting || string(tree[binaryPath].Content) != "binary" {
			t.Errorf("%s: bin/mq %+v", variant, tree[binaryPath].Mode)
		}
		if tree["tests/run.sh"].Mode != modeExecuting {
			t.Errorf("%s: tests/run.sh is not executable", variant)
		}
		if _, ok := tree[caBundlePath]; ok != strings.HasSuffix(variant, "+ca") {
			t.Errorf("%s: CA bundle in the tree: %v", variant, ok)
		}
		for p := range tree {
			if strings.HasSuffix(p, ".tmpl") {
				t.Errorf("%s: %s kept its template suffix", variant, p)
			}
		}
	}
}

func TestConfigLoads(t *testing.T) {
	for _, method := range []string{"squash", "merge"} {
		for _, endpoint := range []string{"", "https://s3.example.test"} {
			s := testSettings(method, nil)
			s.Store.Endpoint, s.Store.PathStyle = endpoint, endpoint != ""
			tree, err := render(s, nil)
			if err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(t.TempDir(), "mergequeue.toml")
			if err := os.WriteFile(name, tree["mergequeue.toml"].Content, 0o644); err != nil {
				t.Fatal(err)
			}
			c, err := config.Load(name)
			if err != nil {
				t.Fatalf("%s: %v\n%s", method, err, tree["mergequeue.toml"].Content)
			}
			if c.MergeMethod != forge.MergeMethod(method) || c.Label != sandboxLabel || c.BaseBranch != sandboxBase ||
				c.Repository != "owner/sandbox" || c.MaxBatch != 4 ||
				!slices.Equal(c.Admission.RequiredChecks, []string{prCheck}) || !slices.Equal(c.CI.Required, []string{ciWorkflow}) ||
				c.CI.Replay != ".github/workflows/mq-replay.yml" || c.CI.Tick != ".github/workflows/"+tickWorkflow ||
				c.Store.URL != s.Store.URL || c.Store.Endpoint != endpoint || c.Store.PathStyle == nil || *c.Store.PathStyle != s.Store.PathStyle {
				t.Errorf("%s: loaded %+v", method, c)
			}
			if _, ok := tree[c.CI.Replay]; !ok {
				t.Errorf("config names %s, which the tree lacks", c.CI.Replay)
			}
			// The ignored-move scenario writes pins/ under squash; merge mode lists nothing.
			if got := c.IgnoreSet.Matches("pins/ignored-move.txt"); got != (method == "squash") {
				t.Errorf("%s: pins/ignored-move.txt ignored = %v", method, got)
			}
			if _, ok := tree[c.CI.Tick]; !ok {
				t.Errorf("config names %s, which the tree lacks", c.CI.Tick)
			}
		}
	}
}

func TestRenderRefusesUnsafeSettings(t *testing.T) {
	for name, edit := range map[string]func(*sandboxSettings){
		"secret name":  func(s *sandboxSettings) { s.Secrets.AppKey = "KEY }} ${{ github.token" },
		"runner label": func(s *sandboxSettings) { s.RunsOn = "a\nb" },
		"method":       func(s *sandboxSettings) { s.Method = "rebase" },
		"store":        func(s *sandboxSettings) { s.Store.URL = "https://bucket" },
	} {
		s := testSettings("squash", nil)
		edit(&s)
		if _, err := render(s, nil); err == nil {
			t.Errorf("%s: render accepted %+v", name, s)
		}
	}
}

func TestParseOptions(t *testing.T) {
	env := func(k string) string {
		return map[string]string{"GITHUB_RUN_ID": "77", "GITHUB_RUN_ATTEMPT": "2"}[k]
	}
	o, err := parseOptions([]string{"--repo", "o/r", "--binary", "mq", "--runs-on", "x", "--store-url", "s3://b/p/",
		"--method", "merge", "--scenarios", "culprit,main-moves"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if o.settings.Store.URL != "s3://b/p/e2e-77-2" {
		t.Errorf("store URL %s", o.settings.Store.URL)
	}
	if !slices.Equal(o.methods, []string{"merge"}) || len(o.scenarios) != 2 || o.scenarios[1].name != "main-moves" {
		t.Errorf("parsed %v %v", o.methods, o.scenarios)
	}
	o, err = parseOptions([]string{"--repo", "o/r", "--binary", "mq", "--runs-on", "x", "--store-url", "s3://b"}, env)
	if err != nil || len(o.methods) != 2 || len(o.scenarios) != len(scenarios) {
		t.Errorf("defaults: %v %v %v", err, o.methods, len(o.scenarios))
	}
	if _, err := parseOptions([]string{"--repo", "o/r", "--binary", "mq", "--runs-on", "x", "--store-url", "s3://b", "--scenarios", "nope"}, env); err == nil {
		t.Error("an unknown scenario was accepted")
	}
}

// TestSuite runs the sandbox's tests/run.sh under sh against each state the scenarios create.
func TestSuite(t *testing.T) {
	tree, err := render(testSettings("squash", nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	script := tree["tests/run.sh"].Content
	all := map[string]junit.Result{"suite::broken": junit.Pass, "suite::parity": junit.Pass, "suite::mainred": junit.Pass}
	with := func(changes map[string]junit.Result) map[string]junit.Result {
		out := map[string]junit.Result{}
		for k, v := range all {
			out[k] = v
		}
		for k, v := range changes {
			out[k] = v
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		cases map[string]string // file under cases/ -> content; nil means no cases directory
		ids   string            // MQ_TEST_IDS_FILE content; empty runs every test
		want  map[string]junit.Result
	}{
		{name: "no cases", want: all},
		{name: "harmless", cases: map[string]string{"a.txt": "harmless change a\n"}, want: all},
		{name: "broken", cases: map[string]string{"a.txt": "harmless\n", "b.txt": "BROKEN\n"}, want: with(map[string]junit.Result{"suite::broken": junit.Fail})},
		{name: "one odd", cases: map[string]string{"x.txt": "ODD\n"}, want: with(map[string]junit.Result{"suite::parity": junit.Fail})},
		{name: "two odd", cases: map[string]string{"x.txt": "ODD\n", "y.txt": "ODD\n"}, want: all},
		{name: "three odd", cases: map[string]string{"x.txt": "ODD\n", "y.txt": "ODD\n", "z.txt": "ODD\n"}, want: with(map[string]junit.Result{"suite::parity": junit.Fail})},
		{name: "main red", cases: map[string]string{"main-red": "main is red\n"}, want: with(map[string]junit.Result{"suite::mainred": junit.Fail})},
		{name: "subset failing", cases: map[string]string{"x.txt": "ODD\n", "b.txt": "BROKEN\n"}, ids: "suite::parity\n",
			want: map[string]junit.Result{"suite::parity": junit.Fail}},
		{name: "subset passing", cases: map[string]string{"x.txt": "ODD\n", "y.txt": "ODD\n"}, ids: "suite::parity\nsuite::mainred\n",
			want: map[string]junit.Result{"suite::parity": junit.Pass, "suite::mainred": junit.Pass}},
		{name: "subset with unknown id", ids: "suite::nope\nsuite::broken\n", want: map[string]junit.Result{"suite::broken": junit.Pass}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, content string, mode os.FileMode) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
					t.Fatal(err)
				}
			}
			write("tests/run.sh", string(script), 0o755)
			for name, content := range tc.cases {
				write("cases/"+name, content, 0o644)
			}
			cmd := exec.Command("sh", "tests/run.sh")
			cmd.Dir = dir
			cmd.Env = os.Environ()
			if tc.ids != "" {
				ids := filepath.Join(t.TempDir(), "ids")
				if err := os.WriteFile(ids, []byte(tc.ids), 0o644); err != nil {
					t.Fatal(err)
				}
				cmd.Env = append(cmd.Env, "MQ_TEST_IDS_FILE="+ids)
			}
			out, err := cmd.CombinedOutput()
			failed := slices.Contains(slices.Collect(maps.Values(tc.want)), junit.Fail)
			var exit *exec.ExitError
			switch {
			case err == nil && failed:
				t.Errorf("exit 0 with a failing test\n%s", out)
			case err != nil && (!failed || !errors.As(err, &exit) || exit.ExitCode() != 1):
				t.Errorf("exit %v, want 1 only when a test fails\n%s", err, out)
			}
			report, err := os.ReadFile(filepath.Join(dir, "reports", "junit.xml"))
			if err != nil {
				t.Fatalf("no JUnit report: %v\n%s", err, out)
			}
			got := map[string]junit.Result{}
			if err := junit.Parse(bytes.NewReader(report), junit.Classname, got); err != nil {
				t.Fatalf("JUnit: %v\n%s", err, report)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("results %v, want %v\n%s", got, tc.want, out)
			}
			for id := range got {
				if !junit.SafeID(id) {
					t.Errorf("%s is not a safe replay id", id)
				}
			}
		})
	}
}

// keys returns a map's keys, sorted.
func keys(t *testing.T, v any) []string {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%v is not a map", v)
	}
	return slices.Sorted(maps.Keys(m))
}
