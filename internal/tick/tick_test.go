package tick

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

var limits = machine.Config{MaxBatch: 2, StartLimit: 5 * time.Minute, BatchTimeout: 30 * time.Minute,
	ReplayLimit: 30 * time.Minute, PublishLimit: 5 * time.Minute}

func twoPRs() *fakeHub {
	return newHub(
		machine.Change{ID: 1, Head: "a", LabeledAt: t0.Add(-2 * time.Minute), Ready: true},
		machine.Change{ID: 2, Head: "b", LabeledAt: t0.Add(-time.Minute), Ready: true})
}

func queue(h *fakeHub, f forge.Forge, c ci.CI) Queue {
	if f == nil {
		f = h
	}
	if c == nil {
		c = h
	}
	return Queue{Forge: f, CI: c, ReadSlots: h.slots, Config: limits, Method: forge.Squash, Version: "test", Log: io.Discard}
}

// run ticks q once a minute until the queue is idle with nothing to do, or n ticks pass.
func run(t *testing.T, q Queue, now *time.Time, n int) Result {
	t.Helper()
	var res Result
	for range n {
		*now = now.Add(time.Minute)
		var err error
		res, err = q.Tick(context.Background(), *now)
		if err == nil && res.Idle {
			return res
		}
	}
	return res
}

// checkMain asserts the queue only ever moved main to the head of a batch whose required
// runs passed.
func checkMain(t *testing.T, h *fakeHub) {
	t.Helper()
	for _, m := range h.mainLog[1:] {
		if !h.pushed[m] && h.runs[m] != machine.RunPassed && !h.replays[m] {
			t.Fatalf("main moved to %s, which neither passed nor was replayed", m)
		}
	}
}

func TestBatchMerges(t *testing.T) {
	h, now := twoPRs(), t0
	res := run(t, queue(h, nil, nil), &now, 20)
	if !res.Idle || h.main != "m0+1+2" {
		t.Fatalf("main %s, last result %+v", h.main, res)
	}
	checkMain(t, h)
}

// A bot commits on top of the fast-forward before the next tick reads main. The batch is
// merged and nothing is built or published again.
func TestLandedAfterBotCommit(t *testing.T) {
	h, now := twoPRs(), t0
	q := queue(h, nil, nil)
	for range 20 {
		now = now.Add(time.Minute)
		if _, err := q.Tick(context.Background(), now); err != nil {
			t.Fatal(err)
		}
		if h.main != "m0" {
			break
		}
	}
	if h.main != "m0+1+2" {
		t.Fatalf("main %s, want the batch m0+1+2", h.main)
	}
	h.push("bot")
	res := run(t, q, &now, 20)
	if !res.Idle || h.main != "bot" || h.builds != 1 {
		t.Fatalf("main %s after %d builds, last result %+v", h.main, h.builds, res)
	}
}

// The incident of 2026-12-13: an issue request GitHub refused stopped the queue for an hour.
func TestReportingFailuresDoNotStopTheQueue(t *testing.T) {
	h, now := twoPRs(), t0
	h.failReport = true
	res := run(t, queue(h, nil, nil), &now, 20)
	if !res.Idle || h.main != "m0+1+2" || h.reports == 0 {
		t.Fatalf("main %s after %d failed reports, last result %+v", h.main, h.reports, res)
	}
}

func TestCulpritRemovedAndTheRestMerge(t *testing.T) {
	h, now := twoPRs(), t0
	h.failed["m0+1+2"] = true
	h.verdict = func(head string) ([]string, []map[string]machine.TestResult) {
		return []string{"t"}, []map[string]machine.TestResult{{"t": machine.Pass}, {"t": machine.Pass}, {"t": machine.Fail}}
	}
	run(t, queue(h, nil, nil), &now, 30)
	if h.main != "m0+1" {
		t.Fatalf("main %s, want m0+1 (change 1 alone)", h.main)
	}
	if slices.ContainsFunc(h.changes, func(c machine.Change) bool { return c.ID == 2 }) {
		t.Fatalf("change 2 still labeled")
	}
	checkMain(t, h)
}

// staleRead returns the record as it was before the other tick moved it.
type staleRead struct {
	*fakeHub
	data   []byte
	commit string
}

func (s staleRead) ReadRecord(context.Context) ([]byte, string, error) { return s.data, s.commit, nil }

func TestConcurrentTicks(t *testing.T) {
	h, now := twoPRs(), t0
	q := queue(h, nil, nil)
	data, commit, _ := h.ReadRecord(context.Background())
	now = now.Add(time.Minute)
	if _, err := q.Tick(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	builds := h.builds
	res, err := queue(h, staleRead{h, data, commit}, nil).Tick(context.Background(), now)
	if err != nil || !strings.Contains(res.Reason, "another tick") {
		t.Fatalf("stale tick: %+v %v", res, err)
	}
	if h.builds != builds {
		t.Fatalf("the losing tick carried out an effect: %d builds, want %d", h.builds, builds)
	}
}

// crashing stops the tick at its nth call to GitHub or CI, as if the process died there.
type crashing struct {
	*fakeHub
	calls, at int
	cancel    context.CancelFunc
}

func (c *crashing) step(ctx context.Context) error {
	c.calls++
	if c.calls == c.at {
		c.cancel()
	}
	return ctx.Err()
}

func (c *crashing) Main(ctx context.Context) (string, error) {
	if err := c.step(ctx); err != nil {
		return "", err
	}
	return c.fakeHub.Main(ctx)
}
func (c *crashing) WriteRecord(ctx context.Context, d []byte, p, m string) (string, error) {
	if err := c.step(ctx); err != nil {
		return "", err
	}
	return c.fakeHub.WriteRecord(ctx, d, p, m)
}
func (c *crashing) BuildBatch(ctx context.Context, k, b string, ms []machine.Member, mm forge.MergeMethod) (machine.Build, error) {
	if err := c.step(ctx); err != nil {
		return machine.Build{}, err
	}
	return c.fakeHub.BuildBatch(ctx, k, b, ms, mm)
}
func (c *crashing) FastForward(ctx context.Context, b, h string) error {
	if err := c.step(ctx); err != nil {
		return err
	}
	return c.fakeHub.FastForward(ctx, b, h)
}
func (c *crashing) StartReplay(ctx context.Context, k, h string, cs []string, f []ci.Job) error {
	if err := c.step(ctx); err != nil {
		return err
	}
	return c.fakeHub.StartReplay(ctx, k, h, cs, f)
}

// TestCrashAtEveryPoint crashes the first ticks of a culprit-then-merge run at every call
// they make, then lets the queue run normally, and checks it still ends with change 1 on
// main, change 2 removed, and main never at an untested commit.
func TestCrashAtEveryPoint(t *testing.T) {
	covered := 0
	for at := 1; ; at++ {
		h, now := twoPRs(), t0
		h.failed["m0+1+2"] = true
		h.verdict = func(string) ([]string, []map[string]machine.TestResult) {
			return []string{"t"}, []map[string]machine.TestResult{{"t": machine.Pass}, {"t": machine.Pass}, {"t": machine.Fail}}
		}
		c := &crashing{fakeHub: h, at: at}
		q := queue(h, c, c)
		for range 12 {
			ctx, cancel := context.WithCancel(context.Background())
			c.cancel, c.calls = cancel, 0
			now = now.Add(time.Minute)
			_, _ = q.Tick(ctx, now)
			cancel()
			c.at -= c.calls // crash once, in whichever tick reaches call number at
			if c.at <= 0 {
				c.at = -1
			}
		}
		if c.at != -1 {
			break // past the last call the first ticks make
		}
		covered++
		run(t, queue(h, nil, nil), &now, 40)
		if h.main != "m0+1" || slices.ContainsFunc(h.changes, func(c machine.Change) bool { return c.ID == 2 }) {
			t.Fatalf("crash at call %d: main %s, changes %v", at, h.main, h.changes)
		}
		checkMain(t, h)
	}
	if covered < 20 {
		t.Fatalf("only %d crash points covered", covered)
	}
	t.Logf("recovered from a crash at each of %d points", covered)
}

func TestNewerRecordStops(t *testing.T) {
	h, now := twoPRs(), t0
	if _, err := h.WriteRecord(context.Background(), []byte(`{"version": 99, "phase": "testing"}`), "", "x"); err != nil {
		t.Fatal(err)
	}
	res, err := queue(h, nil, nil).Tick(context.Background(), now)
	if err != nil || !res.Stopped || h.builds != 0 || h.state != "r1" {
		t.Fatalf("result %+v err %v builds %d state %s", res, err, h.builds, h.state)
	}
}

// A queue with no labeled pull requests is idle: its ticks never post the stopped report, which
// is only for a record this binary cannot read.
func TestEmptyQueueIsNotStopped(t *testing.T) {
	h := newHub()
	res, err := queue(h, nil, nil).Tick(context.Background(), t0)
	if err != nil || res.Stopped || strings.Contains(h.issue, "stopped") {
		t.Fatalf("result %+v err %v issue %q", res, err, h.issue)
	}
}

func TestNewerRecordReportsStopped(t *testing.T) {
	h := twoPRs()
	if _, err := h.WriteRecord(context.Background(), []byte(`{"version": 99, "phase": "testing"}`), "", "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := queue(h, nil, nil).Tick(context.Background(), t0); err != nil || !strings.Contains(h.issue, "stopped") {
		t.Fatalf("err %v issue %q", err, h.issue)
	}
}

func TestUnreadableRecordStartsOver(t *testing.T) {
	h, now := twoPRs(), t0
	if _, err := h.WriteRecord(context.Background(), []byte(`not json`), "", "x"); err != nil {
		t.Fatal(err)
	}
	run(t, queue(h, nil, nil), &now, 20)
	if h.main != "m0+1+2" {
		t.Fatalf("main %s", h.main)
	}
}

var _ = errors.New

type roundCI struct {
	*fakeHub
	jobs       []ci.Job
	dispatched []string
}

func (c *roundCI) Runs(ctx context.Context, head string) (ci.Runs, error) {
	r, err := c.fakeHub.Runs(ctx, head)
	if r.State == machine.RunFailed {
		r.Failed = c.jobs
	}
	return r, err
}

func (c *roundCI) StartReplay(ctx context.Context, key, head string, commits []string, jobs []ci.Job) error {
	if len(jobs) != 1 || !slices.Equal(commits, []string{"m0", "m0+1", "m0+1+2"}) {
		return errors.New("expected one job at all three commits")
	}
	c.dispatched = append(c.dispatched, jobs[0].Name)
	return c.fakeHub.StartReplay(ctx, key, head, commits, jobs)
}

func TestReplayRounds(t *testing.T) {
	for _, culprit := range []bool{false, true} {
		name := "six flaky jobs clear one at a time"
		if culprit {
			name = "first round excludes only the culprit"
		}
		t.Run(name, func(t *testing.T) {
			h := twoPRs()
			h.failed["m0+1+2"] = true
			names := []string{"a", "b", "c", "d", "e", "f"}
			c := &roundCI{fakeHub: h}
			for _, name := range names {
				c.jobs = append(c.jobs, ci.Job{Workflow: "checks", Name: name})
			}
			q := queue(h, nil, c)
			q.OrderReplayJobs = func(_ context.Context, jobs []ci.Job) ([]ci.Job, error) { return jobs, nil }
			h.verdict = func(string) ([]string, []map[string]machine.TestResult) {
				last := machine.Pass
				if culprit {
					last = machine.Fail
				}
				return []string{"test"}, []map[string]machine.TestResult{{"test": machine.Pass}, {"test": machine.Pass}, {"test": last}}
			}
			now := t0
			want := names
			if culprit {
				want = names[:1]
			}
			for i := range want {
				for j := 0; len(c.dispatched) <= i && j < 10; j++ {
					run(t, q, &now, 1)
				}
				if !slices.Equal(c.dispatched, want[:i+1]) || h.main != "m0" {
					t.Fatalf("round %d: dispatched %v, main %s", i+1, c.dispatched, h.main)
				}
			}
			res := run(t, q, &now, 20)
			wantMain := "m0+1+2"
			if culprit {
				wantMain = "m0+1"
			}
			if !res.Idle || h.main != wantMain || !slices.Equal(c.dispatched, want) {
				t.Fatalf("result %+v, main %s, dispatched %v", res, h.main, c.dispatched)
			}
		})
	}
}

func TestReplayMissingAnswers(t *testing.T) {
	const round = "m0+1+2-r1"
	for _, tc := range []struct {
		name          string
		jobs          []ci.Job
		passedAttempt string
		culpritRound  string
		wantDispatch  []string
		wantMain      string
	}{
		{"killed job passes on replay", []ci.Job{{Name: "lost"}}, round, "", []string{round}, "m0+1+2"},
		{"missing slot answers on second attempt", []ci.Job{{Name: "lost"}}, round + "-a2", "", []string{round, round + "-a2"}, "m0+1+2"},
		{"three empty answers end undecided", []ci.Job{{Name: "lost"}}, "", "", []string{round, round + "-a2", round + "-a3"}, "m0"},
		{"missing answers do not hide a culprit", []ci.Job{{Name: "lost"}, {Name: "broken"}}, "", "m0+1+2-r2", []string{round, round + "-a2", round + "-a3", "m0+1+2-r2"}, "m0+1"},
		{"job without any report ends undecided", []ci.Job{{Name: "unreported", Unavailable: true}}, "", "", []string{round}, "m0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := twoPRs()
			h.failed["m0+1+2"] = true
			c := &roundCI{fakeHub: h, jobs: tc.jobs}
			q := queue(h, nil, c)
			q.OrderReplayJobs = func(_ context.Context, jobs []ci.Job) ([]ci.Job, error) { return jobs, nil }
			var attempts []string
			h.verdict = func(id string) ([]string, []map[string]machine.TestResult) {
				attempts = append(attempts, id)
				switch id {
				case tc.passedAttempt:
					p := map[string]machine.TestResult{"job": machine.Pass}
					return []string{"job"}, []map[string]machine.TestResult{p, p, p}
				case tc.culpritRound:
					p := map[string]machine.TestResult{"broken": machine.Pass}
					return []string{"broken"}, []map[string]machine.TestResult{p, p, {"broken": machine.Fail}}
				default:
					return []string{"job"}, []map[string]machine.TestResult{nil, nil, nil}
				}
			}
			now := t0
			res := run(t, q, &now, 25)
			if !res.Idle || h.main != tc.wantMain || !slices.Equal(attempts, tc.wantDispatch) {
				t.Fatalf("result %+v, main %s, observed attempts %v", res, h.main, attempts)
			}
		})
	}
}

// A push before the pass leaves the old content on main until the next batch passes.
func TestKeepTestedPublishesThenBatchesNewHead(t *testing.T) {
	h, now := twoPRs(), t0
	q := queue(h, nil, nil)
	q.Config.KeepTested = true
	if res := run(t, q, &now, 1); res.Phase != machine.Testing {
		t.Fatalf("initial batch: %+v", res)
	}
	h.changes[0].Head = "a-new"
	h.runs["m0+1+2"] = machine.RunPassed
	if res := run(t, q, &now, 2); res.Phase != machine.Idle || h.main != "m0+1+2" {
		t.Fatalf("tested batch did not land: main %s, result %+v", h.main, res)
	}
	if got := h.files["m0+1"]["src/1.go"]; got != "a" {
		t.Fatalf("landed content %q, want a", got)
	}
	if res := run(t, q, &now, 1); res.Phase != machine.Testing {
		t.Fatalf("new head did not start testing: %+v", res)
	}
	if got := h.files["m0+1+2+1"]["src/1.go"]; got != "a-new" {
		t.Fatalf("next batch content %q, want a-new", got)
	}
	if h.main != "m0+1+2" || h.builds != 2 {
		t.Fatalf("main %s after %d builds", h.main, h.builds)
	}
	if res := run(t, q, &now, 20); !res.Idle || h.main != "m0+1+2+1" {
		t.Fatalf("new head did not land: main %s, result %+v", h.main, res)
	}
	checkMain(t, h)
}

func TestKeepTestedCulpritDoesNotRemoveNewHead(t *testing.T) {
	h, now := twoPRs(), t0
	q := queue(h, nil, nil)
	q.Config.KeepTested = true
	h.failed["m0+1+2"] = true
	h.verdict = func(string) ([]string, []map[string]machine.TestResult) {
		return []string{"t"}, []map[string]machine.TestResult{{"t": machine.Pass}, {"t": machine.Pass}, {"t": machine.Fail}}
	}
	if res := run(t, q, &now, 2); res.Phase != machine.Replaying {
		t.Fatalf("initial batch did not start replay: %+v", res)
	}
	h.changes[1].Head = "b-new"
	if res := run(t, q, &now, 1); res.Phase != machine.Idle {
		t.Fatalf("culprit verdict did not end the batch: %+v", res)
	}
	rec, _, err := decode(h.records[h.state])
	if err != nil || rec.Excluded[2].Head != "b" {
		t.Fatalf("exclusions %v, decode error %v, want PR 2 excluded at b", rec.Excluded, err)
	}
	if !slices.ContainsFunc(h.changes, func(c machine.Change) bool { return c.ID == 2 && c.Head == "b-new" }) {
		t.Fatal("the newer head lost its queue label")
	}
	if res := run(t, q, &now, 1); res.Phase != machine.Testing || h.files["m0+1+2"]["src/2.go"] != "b-new" {
		t.Fatalf("newer head was not rebuilt: %+v", res)
	}
}

func TestReplayRetryLosesRecordRace(t *testing.T) {
	h, now := twoPRs(), t0
	h.failed["m0+1+2"] = true
	q := queue(h, nil, nil)
	if res := run(t, q, &now, 2); res.Phase != machine.Replaying {
		t.Fatal(res)
	}
	data, commit, _ := h.ReadRecord(t.Context())
	h.calls = nil
	for range 2 {
		clear(h.replays) // both readers saw no replay
		if _, err := queue(h, staleRead{h, data, commit}, nil).Tick(t.Context(), now); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(strings.Join(h.calls, "\n"), "StartReplay "); n != 1 {
		t.Fatalf("started replay %d times", n)
	}
}

type failedRead struct {
	*fakeHub
	op string
}

func (f failedRead) Main(ctx context.Context) (string, error) {
	if f.op == "main" {
		return "", errors.New("main unavailable")
	}
	return f.fakeHub.Main(ctx)
}

func (f failedRead) Changes(ctx context.Context) ([]forge.Change, error) {
	if f.op == "changes" {
		return nil, errors.New("changes unavailable")
	}
	return f.fakeHub.Changes(ctx)
}

func (f failedRead) Contains(context.Context, string, string) (bool, error) {
	return false, errors.New("ancestry unavailable")
}

func TestDeadlineOnFailedRead(t *testing.T) {
	for _, op := range []string{"main", "changes", "ancestry"} {
		t.Run(op, func(t *testing.T) {
			h := twoPRs()
			rec := machine.Record{Version: machine.Version, Phase: machine.Publishing, Base: h.main,
				Head: "batch", Key: "k", Commits: []string{"batch"}, Members: []machine.Member{{ID: 1, Head: "a"}},
				Deadline: t0, Excluded: map[int]machine.Exclusion{2: {Head: "b", At: t0, Reason: "prior"}}}
			data, err := encode(rec, "test")
			if err != nil {
				t.Fatal(err)
			}
			parent, err := h.WriteRecord(t.Context(), data, "", "publishing")
			if err != nil {
				t.Fatal(err)
			}
			q := queue(h, failedRead{h, op}, nil)
			if _, err := q.Tick(t.Context(), t0); err == nil {
				t.Fatal("missing read error")
			}
			if h.state != parent || h.main != rec.Base {
				t.Fatal("acted before deadline")
			}
			if res, err := q.Tick(t.Context(), t0.Add(time.Minute)); err == nil || res.Phase != machine.Idle {
				t.Fatalf("deadline: %+v, %v", res, err)
			}
			got, _, err := decode(h.records[h.state])
			if err != nil || got.Phase != machine.Idle || got.Excluded[1].Head != "a" || got.Excluded[2].Reason != "prior" || h.main != rec.Base {
				t.Fatalf("after deadline: %+v, %v", got, err)
			}
		})
	}
}
