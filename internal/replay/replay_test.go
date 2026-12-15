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
	if out != "slots=[0,1,2,3,4,5,6,7,8]\n" {
		t.Fatalf("plan output %q; want slots=[0,1,2,3,4,5,6,7,8]", out)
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
	if err := Plan(t.Context(), s, nil, &out); err != nil || out.String() != "slots=[]\n" {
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
	for entry := range 9 {
		if err := Slot(t.Context(), s, []string{fmt.Sprint(entry)}); err != nil {
			t.Fatalf("slot %d: %v", entry, err)
		}
		if got, want := gitCommand(t, "rev-parse", "HEAD"), commits[entry%3]; got != want {
			t.Fatalf("slot %d ran at %s; want %s", entry, got, want)
		}
	}
	jobs, err := ReadSlots(t.Context(), s, commits[2])
	if err != nil {
		t.Fatal(err)
	}
	unit := func(a machine.TestResult) map[string]machine.TestResult {
		return map[string]machine.TestResult{"suite::a": a, "suite::b": machine.Pass}
	}
	lint := func(r machine.TestResult) map[string]machine.TestResult {
		return map[string]machine.TestResult{"job:CI/lint": r}
	}
	absent := map[string]machine.TestResult{"job:E2E/browser": machine.Absent}
	want := []machine.JobResults{
		{Tests: []string{"suite::a", "suite::b"}, Slots: []map[string]machine.TestResult{unit(machine.Pass), unit(machine.Pass), unit(machine.Fail)}},
		{Tests: []string{"job:CI/lint"}, Slots: []map[string]machine.TestResult{lint(machine.Pass), lint(machine.Fail), lint(machine.Fail)}},
		{Tests: []string{"job:E2E/browser"}, Slots: []map[string]machine.TestResult{absent, absent, absent}},
	}
	if !reflect.DeepEqual(jobs, want) {
		t.Fatalf("jobs\n got %v\nwant %v", jobs, want)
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

	if err := Slot(t.Context(), s, []string{"9"}); err == nil {
		t.Error("slot 9 of a nine-entry plan succeeded; want an error")
	}
}

func readSingleJob(t *testing.T, s *dir.Store, head string) ([]string, []map[string]machine.TestResult) {
	t.Helper()
	jobs, err := ReadSlots(t.Context(), s, head)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("ReadSlots = %v, %v; want one job", jobs, err)
	}
	return jobs[0].Tests, jobs[0].Slots
}

func TestReadSlots(t *testing.T) {
	commits := repository(t, 3)
	s := testStore(t)
	head := commits[2]
	if jobs, err := ReadSlots(t.Context(), s, head); err != nil || jobs != nil {
		t.Fatalf("ReadSlots without a plan = %v, %v; want nothing", jobs, err)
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

	tests, slots := readSingleJob(t, s, head)
	if len(slots) != 3 || slots[0] == nil || slots[1] != nil || slots[2] == nil {
		t.Fatalf("ReadSlots with slot 1 missing = %v, %v", tests, slots)
	}
	if v := machine.Judge(tests, slots, members, false); v.Kind != machine.VerdictUndecided {
		t.Fatalf("Judge with a missing slot = %+v; want undecided", v)
	}

	if err := Slot(t.Context(), s, []string{"--head", head, "1"}); err != nil {
		t.Fatal(err)
	}
	tests, slots = readSingleJob(t, s, head)
	if v := machine.Judge(tests, slots, members, false); v.Kind != machine.VerdictCulprit || v.Culprit != 2 {
		t.Fatalf("Judge = %+v; want member 2 the culprit", v)
	}

	// A slot written for another commit is not this plan's result.
	if err := s.Put(t.Context(), "replays/"+head+"/slot-1.json", []byte(`{"index":1,"commit":"`+commits[0]+`","results":{"suite::a":"pass","suite::b":"pass"}}`)); err != nil {
		t.Fatal(err)
	}
	if _, slots := readSingleJob(t, s, head); slots[1] != nil {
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
	tests, slots := readSingleJob(t, s, head)
	if !reflect.DeepEqual(tests, []string{"requested"}) ||
		!reflect.DeepEqual(slots, []map[string]machine.TestResult{{"requested": machine.Pass}}) {
		t.Fatalf("tests %v, slots %v", tests, slots)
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
	head := commits[1]
	planAttempt := func(id string) string {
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
	if got := planAttempt(head); got != "slots=[0,1]\n" {
		t.Fatalf("initial plan: %s", got)
	}
	runSlot(head, "0")
	if got := planAttempt(head + "-a2"); got != "slots=[1]\n" {
		t.Fatalf("expected only the missing slot, got %s", got)
	}
	runSlot(head+"-a2", "1")
	tests, slots := readSingleJob(t, s, head+"-a2")
	id := JobID("checks", "unit")
	if !reflect.DeepEqual(tests, []string{id}) || !reflect.DeepEqual(slots,
		[]map[string]machine.TestResult{{id: machine.Pass}, {id: machine.Pass}}) {
		t.Fatalf("tests %v, slots %v", tests, slots)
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
			head := commits[2]
			planAttempt := func(id string) string {
				t.Helper()
				var out bytes.Buffer
				if err := Plan(t.Context(), s, []string{"--head", id, "--commits", strings.Join(commits, ","), "--jobs",
					`[{"workflow":"checks","name":"unit","run_id":"1","attempt":1}]`}, &out); err != nil {
					t.Fatal(err)
				}
				return out.String()
			}
			if got := planAttempt(head); got != "slots=[0,1,2]\n" {
				t.Fatalf("initial plan: %s", got)
			}
			for k := range commits {
				if err := Slot(t.Context(), s, []string{"--head", head, fmt.Sprint(k)}); err != nil {
					t.Fatal(err)
				}
			}
			tests, slots := readSingleJob(t, s, head)
			wantSlots := []map[string]machine.TestResult{{"broken": machine.NotFound}, {"broken": tc.middle}, {"broken": tc.tip}}
			if !reflect.DeepEqual(slots, wantSlots) {
				t.Fatalf("slots %v, want %v", slots, wantSlots)
			}
			got := machine.Judge(tests, slots, []machine.Member{{ID: 1}, {ID: 2}}, false)
			if got.Kind != tc.verdict.Kind || got.Culprit != tc.verdict.Culprit || got.Missing != tc.verdict.Missing {
				t.Fatalf("verdict %+v, want %+v", got, tc.verdict)
			}
			if got := planAttempt(head + "-a2"); got != tc.retry {
				t.Fatalf("retry plan %q, want %q", got, tc.retry)
			}
		})
	}
}

func TestRetryOneJobAtOneCommit(t *testing.T) {
	commits := repository(t, 2)
	s := testStore(t)
	head := commits[1]
	// Both jobs report the same id. Only the second job fails it at the tip.
	writeFile(t, "result.xml", fmt.Sprintf(suite, fmt.Sprintf(failedCase, "shared")))
	for _, name := range []string{"first", "second"} {
		command := `printf '<testsuite><testcase classname="suite" name="shared"/></testsuite>' > result.xml`
		if name == "second" {
			command += `; if [ "$(cat step)" = 1 ]; then printf '<testsuite><testcase classname="suite" name="shared"><failure/></testcase></testsuite>' > result.xml; fi`
		}
		runReport(t, s, "1", "1", "--job", name, "--junit", "result.xml", "--rerun", command, "--whole", "false")
	}
	t.Setenv("MQ_JOBS", `[{"workflow":"ci","run_id":"1","attempt":1,"name":"first"},
		{"workflow":"ci","run_id":"1","attempt":1,"name":"second"},
		{"workflow":"ci","run_id":"1","attempt":1,"name":"lost","unavailable":true}]`)
	t.Setenv("MQ_COMMITS", strings.Join(commits, ","))
	attempt := func(id, want string, entries ...string) {
		t.Helper()
		t.Setenv("MQ_HEAD", id)
		var out bytes.Buffer
		if err := Plan(t.Context(), s, nil, &out); err != nil || out.String() != want {
			t.Fatalf("plan %s = %q, %v, want %q", id, out.String(), err, want)
		}
		for _, entry := range entries {
			if err := Slot(t.Context(), s, []string{entry}); err != nil {
				t.Fatal(err)
			}
		}
	}
	attempt(head, "slots=[0,1,2,3,4,5]\n", "0", "1", "2")
	// A late report cannot add retries for a job recorded as unavailable.
	runReport(t, s, "1", "1", "--job", "lost", "--whole", "true")
	attempt(head+"-a2", "slots=[3]\n", "3")
	attempt(head+"-a3", "slots=[]\n")
	jobs, err := ReadSlots(t.Context(), s, head+"-a3")
	if err != nil || len(jobs) != 3 || jobs[0].Slots[1]["suite::shared"] != machine.Pass ||
		jobs[1].Slots[1]["suite::shared"] != machine.Fail || jobs[1].Slots[0]["suite::shared"] != machine.Pass {
		t.Fatalf("results across attempts = %+v, %v", jobs, err)
	}
}

func TestRetryMatrixForEverySubset(t *testing.T) {
	s := testStore(t)
	for _, name := range []string{"a", "b"} {
		runReport(t, s, "1", "1", "--job", name, "--whole", "true")
	}
	t.Setenv("MQ_JOBS", `[{"workflow":"ci","run_id":"1","attempt":1,"name":"a"},
		{"workflow":"ci","run_id":"1","attempt":1,"name":"b"}]`)
	for mask := range 16 {
		head := fmt.Sprintf("%040x", mask+1)
		main := strings.Repeat("0", 40)
		t.Setenv("MQ_COMMITS", main+","+head)
		t.Setenv("MQ_HEAD", head+"-a2")
		var missing []string
		for i, pair := range []struct{ name, commit string }{{"a", main}, {"a", head}, {"b", main}, {"b", head}} {
			if mask&(1<<i) == 0 {
				missing = append(missing, fmt.Sprint(i))
				continue
			}
			key := fmt.Sprintf("replays/%s/slot-%d.json", head, i)
			got := slot{Index: i, Commit: pair.commit, Results: map[string]machine.TestResult{JobID("ci", pair.name): machine.Pass}}
			if err := putJSON(t.Context(), s, key, got); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		want := "slots=[" + strings.Join(missing, ",") + "]\n"
		if err := Plan(t.Context(), s, nil, &out); err != nil || out.String() != want {
			t.Fatalf("answered %04b: plan = %q, %v, want %q", mask, out.String(), err, want)
		}
	}
}
