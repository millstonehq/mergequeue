package replay

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/machine"
	"github.com/millstonehq/mergequeue/internal/store/dir"
)

func testStore(t *testing.T) *dir.Store {
	t.Helper()
	s, err := dir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func gitCommand(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repository makes a git repository in a new working directory with one commit per step;
// the file `step` holds the commit's index.
func repository(t *testing.T, steps int) []string {
	t.Chdir(t.TempDir())
	gitCommand(t, "init", "-q", "-b", "fixture")
	var commits []string
	for i := range steps {
		if err := os.WriteFile("step", []byte(fmt.Sprint(i)), 0600); err != nil {
			t.Fatal(err)
		}
		gitCommand(t, "add", "step")
		gitCommand(t, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-q", "--no-gpg-sign", "-m", "Step")
		commits = append(commits, gitCommand(t, "rev-parse", "HEAD"))
	}
	return commits
}

func writeFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// runReport runs `mq report` as job of run/attempt would.
func runReport(t *testing.T, s *dir.Store, run, attempt string, args ...string) {
	t.Helper()
	t.Setenv("GITHUB_RUN_ID", run)
	t.Setenv("GITHUB_RUN_ATTEMPT", attempt)
	if err := Report(t.Context(), s, args); err != nil {
		t.Fatal(err)
	}
}

const (
	suite      = `<testsuite>%s</testsuite>`
	failedCase = `<testcase classname="suite" name="%s"><failure/></testcase>`
	passedCase = `<testcase classname="suite" name="%s"/>`
)

// unitRerun reruns suite::a and suite::b: a fails from commit 2 on, b always passes. It
// records its environment in $ENV_OUT/env-<step> and refuses a wrong id list.
const unitRerun = `env > "$ENV_OUT/env-$(cat step)"
test "$(cat "$MQ_TEST_IDS_FILE")" = "$(printf 'suite::a\nsuite::b')" || exit 2
a=''
if [ "$(cat step)" -ge 2 ]; then a='<failure/>'; fi
printf '<testsuite><testcase classname="suite" name="a">%s</testcase><testcase classname="suite" name="b"/></testsuite>' "$a" > reports/out.xml
[ -z "$a" ]`

// setup reports three failed jobs and plans the replay over commits:
//   - CI/unit (run 10, attempt 2) failed suite::a and suite::b and reruns them by id;
//   - CI/lint (run 10, attempt 2) reported no test cases; its whole command fails from commit 1;
//   - E2E/browser (run 11, attempt 1) left no report.
func setup(t *testing.T, s *dir.Store, commits []string) string {
	t.Helper()
	writeFile(t, "reports/out.xml", fmt.Sprintf(suite, fmt.Sprintf(failedCase, "a")+fmt.Sprintf(failedCase, "b")+fmt.Sprintf(passedCase, "c")))
	runReport(t, s, "10", "2", "--job", "unit", "--junit", "reports/**/*.xml", "--rerun", unitRerun, "--whole", "exit 1")
	runReport(t, s, "10", "2", "--job", "lint", "--whole", `test "$(cat step)" = 0`)
	jobs := `[{"workflow":"CI","run_id":"10","attempt":2,"name":"unit"},` +
		`{"workflow":"CI","run_id":"10","attempt":2,"name":"lint"},` +
		`{"workflow":"E2E","run_id":"11","attempt":1,"name":"browser"},` +
		`{"workflow":"CI","run_id":"10","attempt":2,"name":"unit"}]`
	head := commits[len(commits)-1]
	var out bytes.Buffer
	args := []string{"--head", head, "--commits", strings.Join(commits, ","), "--jobs", jobs}
	if err := Plan(t.Context(), s, args, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestPlanCoversEveryFailedJob(t *testing.T) {
	commits := repository(t, 3)
	s := testStore(t)
	out := setup(t, s, commits)
	if out != "slots=[0,1,2]\n" {
		t.Fatalf("plan output %q; want slots=[0,1,2]", out)
	}
	p, err := getJSON[plan](t.Context(), s, "replays/"+commits[2]+"/plan.json")
	if err != nil || p == nil {
		t.Fatalf("plan.json: %v, %v", p, err)
	}
	wantTests := []string{"job:CI/lint", "job:E2E/browser", "suite::a", "suite::b"}
	if !reflect.DeepEqual(p.Tests, wantTests) || !reflect.DeepEqual(p.Commits, commits) || p.Head != commits[2] {
		t.Fatalf("plan tests %v, commits %v, head %s", p.Tests, p.Commits, p.Head)
	}
	if len(p.Jobs) != 3 {
		t.Fatalf("plan has %d jobs; want 3 (the duplicate dropped): %+v", len(p.Jobs), p.Jobs)
	}
	unit, lint, browser := p.Jobs[0], p.Jobs[1], p.Jobs[2]
	if !reflect.DeepEqual(unit.IDs, []string{"suite::a", "suite::b"}) || unit.Whole || unit.Command != unitRerun || unit.JUnit != "reports/**/*.xml" {
		t.Errorf("unit: %+v", unit)
	}
	if !reflect.DeepEqual(lint.IDs, []string{"job:CI/lint"}) || !lint.Whole || lint.Command != `test "$(cat step)" = 0` {
		t.Errorf("lint: %+v", lint)
	}
	if !reflect.DeepEqual(browser.IDs, []string{"job:E2E/browser"}) || browser.Command != "" {
		t.Errorf("browser: %+v", browser)
	}
}

func TestPlanReadsInputsFromTheEnvironment(t *testing.T) {
	commits := repository(t, 2)
	s := testStore(t)
	t.Setenv("MQ_HEAD", commits[1])
	t.Setenv("MQ_COMMITS", strings.Join(commits, ","))
	t.Setenv("MQ_JOBS", `[]`)
	var out bytes.Buffer
	if err := Plan(t.Context(), s, nil, &out); err != nil || out.String() != "slots=[0,1]\n" {
		t.Fatalf("Plan = %q, %v", out.String(), err)
	}
	for _, bad := range [][]string{
		{"--head", "main"},
		{"--commits", commits[0] + ",HEAD~1"},
		{"--jobs", `{"not":"a list"}`},
		{"--jobs", `[{"workflow":"CI","run_id":"../x","attempt":1,"name":"unit"}]`},
	} {
		if err := Plan(t.Context(), s, bad, io.Discard); err == nil {
			t.Errorf("Plan %v succeeded; want an error", bad)
		}
	}
}

func TestSlot(t *testing.T) {
	commits := repository(t, 3)
	s := testStore(t)
	setup(t, s, commits)
	envOut := t.TempDir()
	t.Setenv("ENV_OUT", envOut)
	for _, name := range withheld {
		t.Setenv(name, "secret-"+name)
	}
	t.Setenv("MQ_HEAD", commits[2])
	for k := range commits {
		if err := Slot(t.Context(), s, []string{fmt.Sprint(k)}); err != nil {
			t.Fatalf("slot %d: %v", k, err)
		}
		if got := gitCommand(t, "rev-parse", "HEAD"); got != commits[k] {
			t.Fatalf("slot %d ran at %s; want %s", k, got, commits[k])
		}
	}
	_, slots, err := ReadSlots(t.Context(), s, commits[2])
	if err != nil {
		t.Fatal(err)
	}
	result := func(a, b, lint machine.TestResult) map[string]machine.TestResult {
		return map[string]machine.TestResult{"suite::a": a, "suite::b": b, "job:CI/lint": lint, "job:E2E/browser": machine.Absent}
	}
	want := []map[string]machine.TestResult{
		result(machine.Pass, machine.Pass, machine.Pass),
		result(machine.Pass, machine.Pass, machine.Fail),
		result(machine.Fail, machine.Pass, machine.Fail),
	}
	if !reflect.DeepEqual(slots, want) {
		t.Fatalf("slots\n got %v\nwant %v", slots, want)
	}
	for k := range commits {
		env, err := os.ReadFile(filepath.Join(envOut, "env-"+fmt.Sprint(k)))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range withheld {
			if strings.Contains(string(env), name+"=") {
				t.Errorf("slot %d: %s reached the rerun command", k, name)
			}
		}
		if !strings.Contains(string(env), "MQ_TEST_IDS_FILE=") || !strings.Contains(string(env), "ENV_OUT=") {
			t.Errorf("slot %d: the rerun command lost its environment", k)
		}
	}

	if err := Slot(t.Context(), s, []string{"3"}); err == nil {
		t.Error("slot 3 of a three-commit plan succeeded; want an error")
	}
}

func TestReadSlots(t *testing.T) {
	commits := repository(t, 3)
	s := testStore(t)
	head := commits[2]
	if tests, slots, err := ReadSlots(t.Context(), s, head); err != nil || tests != nil || slots != nil {
		t.Fatalf("ReadSlots without a plan = %v, %v, %v; want nothing", tests, slots, err)
	}
	// Only unit failed: its suite::a breaks at commit 2.
	writeFile(t, "reports/out.xml", fmt.Sprintf(suite, fmt.Sprintf(failedCase, "a")+fmt.Sprintf(failedCase, "b")))
	runReport(t, s, "10", "1", "--job", "unit", "--junit", "reports/**/*.xml", "--rerun", unitRerun, "--whole", "exit 1")
	jobs := `[{"workflow":"CI","run_id":"10","attempt":1,"name":"unit"}]`
	if err := Plan(t.Context(), s, []string{"--head", head, "--commits", strings.Join(commits, ","), "--jobs", jobs}, io.Discard); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENV_OUT", t.TempDir())
	for _, k := range []string{"0", "2"} {
		if err := Slot(t.Context(), s, []string{"--head", head, k}); err != nil {
			t.Fatal(err)
		}
	}
	members := []machine.Member{{ID: 1, Head: commits[1]}, {ID: 2, Head: commits[2]}}

	tests, slots, err := ReadSlots(t.Context(), s, head)
	if err != nil || len(slots) != 3 || slots[0] == nil || slots[1] != nil || slots[2] == nil {
		t.Fatalf("ReadSlots with slot 1 missing = %v, %v, %v", tests, slots, err)
	}
	if v := machine.Judge(tests, slots, members, false); v.Kind != machine.VerdictUndecided {
		t.Fatalf("Judge with a missing slot = %+v; want undecided", v)
	}

	if err := Slot(t.Context(), s, []string{"--head", head, "1"}); err != nil {
		t.Fatal(err)
	}
	tests, slots, err = ReadSlots(t.Context(), s, head)
	if err != nil {
		t.Fatal(err)
	}
	if v := machine.Judge(tests, slots, members, false); v.Kind != machine.VerdictCulprit || v.Culprit != 2 {
		t.Fatalf("Judge = %+v; want member 2 the culprit", v)
	}

	// A slot written for another commit is not this plan's result.
	if err := s.Put(t.Context(), "replays/"+head+"/slot-1.json", []byte(`{"index":1,"commit":"`+commits[0]+`","results":{"suite::a":"pass","suite::b":"pass"}}`)); err != nil {
		t.Fatal(err)
	}
	if _, slots, _ := ReadSlots(t.Context(), s, head); slots[1] != nil {
		t.Fatalf("slot for another commit read as %v; want nil", slots[1])
	}
}

func TestReportRejectsRerunWithoutJUnit(t *testing.T) {
	s := testStore(t)
	t.Chdir(t.TempDir())
	t.Setenv("GITHUB_RUN_ID", "1")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	if err := Report(t.Context(), s, []string{"--job", "unit", "--rerun", "true", "--whole", "true"}); err == nil {
		t.Fatal("report with --rerun and no --junit succeeded")
	}
	if err := Report(t.Context(), s, []string{"--job", "unit", "--junit", "none/*.xml"}); err == nil {
		t.Fatal("report without --whole succeeded")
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
	for i := range count {
		fmt.Fprintf(&xml, `<testcase classname="suite" name="test_%05d_%s"><failure/></testcase>`, i, strings.Repeat("x", 60))
	}
	io.WriteString(&xml, "</testsuite>")
	writeFile(t, "large.xml", xml.String())
	args := []string{"--job", "test", "--junit", "large.xml", "--rerun", "true", "--whole", "true"}
	if err := Report(ctx, s, args); err != nil {
		t.Fatal(err)
	}
	data, ok, err := s.Get(ctx, "reports/100/1/test/0.xml")
	if err != nil || !ok || !bytes.Equal(data, xml.Bytes()) {
		t.Fatalf("large report: found %t, %v", ok, err)
	}
	writeFile(t, "large.xml", `<testsuite><testcase name="host:secret@example.test"/></testsuite>`)
	t.Setenv("GITHUB_RUN_ATTEMPT", "2")
	if err := Report(ctx, s, args); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsafe report error: %v", err)
	}
	keys, err := s.List(ctx, "reports/100/2/")
	if err != nil || len(keys) != 0 {
		t.Fatalf("unsafe report wrote %d objects: %v", len(keys), err)
	}
}

func TestRoundWarnsAboutUnrequestedTests(t *testing.T) {
	commits := repository(t, 1)
	head := commits[0] + "-r2"
	s := testStore(t)
	r := report{Whole: "true", Rerun: `printf '%s' '<testsuite><testcase name="requested"/><testcase name="extra"><failure/></testcase></testsuite>' > result.xml`, JUnit: "result.xml"}
	if err := s.Put(t.Context(), "reports/1/1/unit/0.xml", []byte(`<testsuite><testcase name="requested"><failure/></testcase></testsuite>`)); err != nil {
		t.Fatal(err)
	}
	r.Files = 1
	if err := putJSON(t.Context(), s, "reports/1/1/unit/report.json", r); err != nil {
		t.Fatal(err)
	}
	args := []string{"--head", head, "--commits", commits[0], "--jobs", `[{"workflow":"checks","name":"unit","run_id":"1","attempt":1}]`}
	if err := Plan(t.Context(), s, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	out, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	stderr := os.Stderr
	os.Stderr = out
	err = Slot(t.Context(), s, []string{"--head", head, "0"})
	os.Stderr = stderr
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "rerun ran 1 tests that were not requested: the rerun command ignores $MQ_TEST_IDS_FILE") {
		t.Fatalf("missing warning: %s", log)
	}
	tests, slots, err := ReadSlots(t.Context(), s, head)
	if err != nil || !reflect.DeepEqual(tests, []string{"requested"}) ||
		!reflect.DeepEqual(slots, []map[string]machine.TestResult{{"requested": machine.Pass}}) {
		t.Fatalf("tests %v, slots %v, error %v", tests, slots, err)
	}
}

func TestOrderJobsPrefersFailingTestIDs(t *testing.T) {
	s := testStore(t)
	idJob := ci.Job{Workflow: "later", Name: "unit", RunID: "1", Attempt: 1}
	wholeZ := ci.Job{Workflow: "first", Name: "z", RunID: "2", Attempt: 1}
	wholeA := ci.Job{Workflow: "first", Name: "a", RunID: "2", Attempt: 1}
	if err := putJSON(t.Context(), s, "reports/1/1/unit/report.json", report{Rerun: "true", Files: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(t.Context(), "reports/1/1/unit/0.xml", []byte(`<testsuite><testcase name="test"><failure/></testcase></testsuite>`)); err != nil {
		t.Fatal(err)
	}
	got, err := OrderJobs(t.Context(), s, []ci.Job{wholeZ, idJob, wholeA, wholeA})
	wholeA.Unavailable, wholeZ.Unavailable = true, true
	if want := []ci.Job{idJob, wholeA, wholeZ}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ordered jobs %v, error %v; want %v", got, err, want)
	}
}

func TestStartReportAndRetryOnlyMissingSlots(t *testing.T) {
	commits := repository(t, 2)
	s := testStore(t)
	t.Setenv("GITHUB_RUN_ID", "1")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	if err := Report(t.Context(), s, []string{"--start", "--job", "unit", "--rerun", "true"}); err != nil {
		t.Fatal(err)
	}
	round := commits[1] + "-r1"
	planRound := func(id string) string {
		t.Helper()
		var out bytes.Buffer
		args := []string{"--head", id, "--commits", strings.Join(commits, ","), "--jobs",
			`[{"workflow":"checks","name":"unit","run_id":"1","attempt":1}]`}
		if err := Plan(t.Context(), s, args, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	runSlot := func(id, index string) {
		t.Helper()
		if err := Slot(t.Context(), s, []string{"--head", id, index}); err != nil {
			t.Fatal(err)
		}
	}
	if got := planRound(round); got != "slots=[0,1]\n" {
		t.Fatalf("initial plan: %s", got)
	}
	runSlot(round, "0")
	if got := planRound(round + "-a2"); got != "slots=[1]\n" {
		t.Fatalf("expected only the missing slot, got %s", got)
	}
	runSlot(round+"-a2", "1")
	tests, slots, err := ReadSlots(t.Context(), s, round+"-a2")
	id := JobID("checks", "unit")
	if err != nil || !reflect.DeepEqual(tests, []string{id}) || !reflect.DeepEqual(slots,
		[]map[string]machine.TestResult{{id: machine.Pass}, {id: machine.Pass}}) {
		t.Fatalf("tests %v, slots %v, error %v", tests, slots, err)
	}
}

func TestMissingTestDoesNotHideCulprit(t *testing.T) {
	slots := []map[string]machine.TestResult{
		{"broken": machine.Pass},
		{"broken": machine.Fail},
	}
	members := []machine.Member{{ID: 1}}
	verdict := machine.Judge([]string{"absent", "broken"}, slots, members, false)
	if verdict.Kind != machine.VerdictCulprit || verdict.Culprit != 1 ||
		!reflect.DeepEqual(verdict.Tests, []string{"broken"}) {
		t.Fatalf("verdict %+v", verdict)
	}
	verdict = machine.Judge([]string{"broken"}, []map[string]machine.TestResult{nil, {"broken": machine.Pass}}, members, false)
	if verdict.Kind != machine.VerdictUndecided || !verdict.Missing {
		t.Fatalf("missing slot yielded %+v", verdict)
	}
}

func TestReplayDistinguishesMissingAnswerFromTestNotFound(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command string
		middle  machine.TestResult
		tip     machine.TestResult
		retry   string
		verdict machine.Verdict
	}{
		{"test introduced at tip", "", machine.NotFound, machine.Fail, "slots=[]\n", machine.Verdict{Kind: machine.VerdictCulprit, Culprit: 2}},
		{"middle rerun killed", `if [ "$(cat step)" = 1 ]; then kill -KILL "$$"; fi`, machine.Absent, machine.Fail, "slots=[1]\n", machine.Verdict{Kind: machine.VerdictUndecided, Missing: true}},
		{"middle report unreadable", `if [ "$(cat step)" = 1 ]; then printf '<' > result.xml; fi`, machine.Absent, machine.Fail, "slots=[1]\n", machine.Verdict{Kind: machine.VerdictUndecided, Missing: true}},
		{"middle report missing", `if [ "$(cat step)" = 1 ]; then rm result.xml; fi`, machine.Absent, machine.Fail, "slots=[1]\n", machine.Verdict{Kind: machine.VerdictUndecided, Missing: true}},
		{"test not found at tip", `printf '<testsuite/>' > result.xml`, machine.NotFound, machine.NotFound, "slots=[]\n", machine.Verdict{Kind: machine.VerdictUndecided}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commits := repository(t, 3)
			s := testStore(t)
			failure := `<testsuite><testcase name="broken"><failure/></testcase></testsuite>`
			writeFile(t, "result.xml", failure)
			command := fmt.Sprintf(`printf '<testsuite/>' > result.xml
if [ "$(cat step)" = 2 ]; then printf '%%s' '%s' > result.xml; fi
%s`, failure, tc.command)
			runReport(t, s, "1", "1", "--job", "unit", "--junit", "result.xml", "--rerun", command, "--whole", "false")
			round := commits[2] + "-r1"
			planRound := func(id string) string {
				t.Helper()
				var out bytes.Buffer
				if err := Plan(t.Context(), s, []string{"--head", id, "--commits", strings.Join(commits, ","), "--jobs",
					`[{"workflow":"checks","name":"unit","run_id":"1","attempt":1}]`}, &out); err != nil {
					t.Fatal(err)
				}
				return out.String()
			}
			if got := planRound(round); got != "slots=[0,1,2]\n" {
				t.Fatalf("initial plan: %s", got)
			}
			for k := range commits {
				if err := Slot(t.Context(), s, []string{"--head", round, fmt.Sprint(k)}); err != nil {
					t.Fatal(err)
				}
			}
			tests, slots, err := ReadSlots(t.Context(), s, round)
			wantSlots := []map[string]machine.TestResult{{"broken": machine.NotFound}, {"broken": tc.middle}, {"broken": tc.tip}}
			if err != nil || !reflect.DeepEqual(slots, wantSlots) {
				t.Fatalf("slots %v, want %v, error %v", slots, wantSlots, err)
			}
			got := machine.Judge(tests, slots, []machine.Member{{ID: 1}, {ID: 2}}, false)
			if got.Kind != tc.verdict.Kind || got.Culprit != tc.verdict.Culprit || got.Missing != tc.verdict.Missing {
				t.Fatalf("verdict %+v, want %+v", got, tc.verdict)
			}
			if got := planRound(round + "-a2"); got != tc.retry {
				t.Fatalf("retry plan %q, want %q", got, tc.retry)
			}
		})
	}
}
