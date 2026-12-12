package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/core"
	"github.com/millstonehq/mergequeue/internal/junit"
	"github.com/millstonehq/mergequeue/internal/store/dir"
)

func gitCommand(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func testStore(t *testing.T) *dir.Store {
	t.Helper()
	s, err := dir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestReplayAtThreeCommits(t *testing.T) {
	t.Chdir(t.TempDir())
	gitCommand(t, "init", "-q", "-b", "replay-fixture")
	var commits []string
	for i := 0; i < 3; i++ {
		if err := os.WriteFile("step", []byte(fmt.Sprint(i)), 0600); err != nil {
			t.Fatal(err)
		}
		gitCommand(t, "add", "step")
		gitCommand(t, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-q", "--no-gpg-sign", "-m", "Step")
		commits = append(commits, gitCommand(t, "rev-parse", "HEAD"))
	}
	batch := &core.Batch{Key: "key", Base: commits[0], Members: []core.Member{{Commit: commits[1]}, {Commit: commits[2]}}}
	const pattern = "reports/**/*.xml"
	const prefix = "runs/key/"
	if err := os.MkdirAll("reports/sub", 0700); err != nil {
		t.Fatal(err)
	}
	const failing = `<testsuite><testcase classname="suite" name="case"><failure/></testcase></testsuite>`
	const passing = `<testsuite><testcase classname="suite" name="case"/></testsuite>`
	if err := os.WriteFile("reports/sub/test.xml", []byte(failing), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"failing_junit", "passing_junit", "whole_only"} {
		t.Run(mode, func(t *testing.T) {
			whole := mode != "failing_junit"
			ctx := t.Context()
			s := testStore(t)
			if err := os.WriteFile("reports/sub/test.xml", []byte(failing), 0600); err != nil {
				t.Fatal(err)
			}
			if whole {
				if err := os.WriteFile("reports/sub/test.xml", []byte(passing), 0600); err != nil {
					t.Fatal(err)
				}
			}
			const rerun = `test "$(cat "$MQ_TEST_IDS_FILE")" = 'suite::case' || exit 2
if test "$(cat step)" = 0; then
	printf '%s' '` + passing + `' > reports/sub/test.xml
else
	printf '%s' '` + failing + `' > reports/sub/test.xml
	exit 1
fi`
			t.Setenv("GITHUB_RUN_ID", "10")
			t.Setenv("GITHUB_RUN_ATTEMPT", "2")
			args := []string{"--job", "test", "--whole", `test "$(cat step)" = 0`}
			if mode != "whole_only" {
				args = append(args, "--junit", pattern, "--rerun", rerun)
			}
			if err := report(ctx, s, args); err != nil {
				t.Fatal(err)
			}
			jobs := []ci.Job{
				{Workflow: "z", Name: "a", RunID: "other", Attempt: 1},
				{Workflow: "a", Name: "test", RunID: "10", Attempt: 2},
				{Workflow: "a", Name: "earlier", RunID: "other", Attempt: 1, Passed: true},
			}
			if err := writePlan(ctx, s, batch, jobs); err != nil {
				t.Fatal(err)
			}
			plan, err := getJSON[replayPlan](ctx, s, prefix+"plan.json")
			if err != nil || plan == nil {
				t.Fatalf("plan: %v, %v", plan, err)
			}
			id := "suite::case"
			if whole {
				id = "job:a/test"
			}
			if plan.WholeJob != whole || len(plan.Tests) != 1 || plan.Tests[0] != id {
				t.Fatalf("unexpected plan: %+v", plan)
			}
			if err := writeSlot(ctx, s, prefix, plan, 8); err != nil {
				t.Fatal(err)
			}
			if _, found, err := s.Get(ctx, prefix+"slot-8.json"); err != nil || found {
				t.Fatalf("unused matrix slot wrote a record: found=%t, err=%v", found, err)
			}
			if err := writeVerdict(ctx, s, prefix, plan); err != nil {
				t.Fatal(err)
			}
			missing, err := getJSON[core.Verdict](ctx, s, prefix+"verdict.json")
			if err != nil || missing == nil || missing.Kind != core.VerdictUndecided {
				t.Fatalf("missing results verdict: %+v, %v", missing, err)
			}
			for i, commit := range commits {
				if err := writeSlot(ctx, s, prefix, plan, i); err != nil {
					t.Fatal(err)
				}
				slot, err := getJSON[core.Slot](ctx, s, fmt.Sprintf("%sslot-%d.json", prefix, i))
				want := core.TestFail
				if i == 0 {
					want = core.TestPass
				}
				if err != nil || slot == nil || slot.Commit != commit || slot.Results[id] != want {
					t.Fatalf("slot %d: %+v, %v", i, slot, err)
				}
			}
			if err := writeVerdict(ctx, s, prefix, plan); err != nil {
				t.Fatal(err)
			}
			v, err := getJSON[core.Verdict](ctx, s, prefix+"verdict.json")
			if err != nil || v == nil || v.Kind != core.VerdictCulprit || v.Culprit != 0 {
				t.Fatalf("verdict: %+v, %v", v, err)
			}
		})
	}
}

func TestReportLargeAndUnsafe(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	t.Chdir(t.TempDir())
	t.Setenv("GITHUB_RUN_ID", "100")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	var xml bytes.Buffer
	io.WriteString(&xml, "<testsuite>")
	const count = 50000
	for i := 0; i < count; i++ {
		fmt.Fprintf(&xml, `<testcase classname="suite" name="test_%05d_%s"><failure/></testcase>`, i, strings.Repeat("x", 60))
	}
	io.WriteString(&xml, "</testsuite>")
	if err := os.WriteFile("large.xml", xml.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--job", "test", "--junit", "large.xml", "--rerun", "true", "--whole", "true"}
	if err := report(ctx, s, args); err != nil {
		t.Fatal(err)
	}
	data, ok, err := s.Get(ctx, "reports/100/1/test/0.xml")
	if err != nil || !ok || !bytes.Equal(data, xml.Bytes()) {
		t.Fatalf("large report: found %t, %v", ok, err)
	}
	results := make(map[string]junit.Result)
	if err := junit.Parse(bytes.NewReader(data), junit.Classname, results); err != nil || len(results) != count {
		t.Fatalf("parsed %d cases: %v", len(results), err)
	}
	const unsafe = `<testsuite><testcase name="host:secret@example.test"/></testsuite>`
	if err := os.WriteFile("large.xml", []byte(unsafe), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_RUN_ATTEMPT", "2")
	if err := report(ctx, s, args); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsafe report error: %v", err)
	}
	keys, err := s.List(ctx, "reports/100/2/")
	if err != nil || len(keys) != 0 {
		t.Fatalf("unsafe report wrote %d objects: %v", len(keys), err)
	}
}
