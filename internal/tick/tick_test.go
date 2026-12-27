package tick

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
		machine.Change{ID: 1, Head: "a", LabeledAt: t0.Add(-2 * time.Minute), Readiness: machine.Readiness{State: machine.Ready}},
		machine.Change{ID: 2, Head: "b", LabeledAt: t0.Add(-time.Minute), Readiness: machine.Readiness{State: machine.Ready}})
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
	checkMerged(t, h, "a", "b")
}

// checkMerged: each merged head's last "merge queue" status says it merged.
func checkMerged(t *testing.T, h *fakeHub, heads ...string) {
	t.Helper()
	for _, head := range heads {
		if s := h.statuses[head]; s.State != forge.StatusSuccess || s.Description != "Merged by the merge queue" {
			t.Errorf("status on merged head %s: %+v", head, s)
		}
	}
}

// The published batch renames the queue label, so the tick after the fast-forward lists
// neither PR. Both are still commented and, in squash mode, closed (#2692).
func TestMergedAfterLabelChange(t *testing.T) {
	h, now := twoPRs(), t0
	q := queue(h, nil, nil)
	for range 20 {
		if h.main != "m0" {
			break
		}
		now = now.Add(time.Minute)
		if _, err := q.Tick(context.Background(), now); err != nil {
			t.Fatal(err)
		}
	}
	h.mu.Lock()
	h.changes = nil
	h.mu.Unlock()
	run(t, q, &now, 5)
	if h.main != "m0+1+2" {
		t.Fatalf("main %s, want the batch m0+1+2", h.main)
	}
	checkMerged(t, h, "a", "b")
	for _, id := range []int{1, 2} {
		if !strings.Contains(h.comments[id], "Merged by the merge queue in m0+1+2.") || !h.closed[id] {
			t.Errorf("PR %d: comment %q, closed %v", id, h.comments[id], h.closed[id])
		}
	}
}

// A labelled PR whose label event cannot be read is told so, not that its checks are
// pending, and the status is replaced once the same label time reads again (#2790).
func TestUnreadLabelTimeStatus(t *testing.T) {
	h, now := newHub(machine.Change{ID: 1, Head: "a", LabeledAt: t0}), t0
	q := queue(h, nil, nil)
	run(t, q, &now, 2)
	set := func(at time.Time) {
		h.mu.Lock()
		h.changes[0].LabeledAt = at
		h.mu.Unlock()
		run(t, q, &now, 1)
	}
	set(time.Time{})
	if got := h.statuses["a"].Description; got != labelTimeUnread {
		t.Fatalf("status %q, want %q", got, labelTimeUnread)
	}
	// The same label time reads again while the checks are pending: the record is unchanged.
	set(t0)
	if got := h.statuses["a"].Description; got != "Waiting for its own required checks" {
		t.Fatalf("status %q after the label time read again", got)
	}
}

// A labelled change the forge will not admit says why, on its status and in the tick's log
// line; before, both said only that its checks were pending.
func TestWaitingReasonIsReported(t *testing.T) {
	h, now := newHub(machine.Change{ID: 1, Head: "a", LabeledAt: t0,
		Readiness: machine.Readiness{State: machine.Pending, Reason: "approval is missing"}}), t0
	var log bytes.Buffer
	q := queue(h, nil, nil)
	q.Log = &log
	run(t, q, &now, 1)
	if got := h.statuses["a"].Description; got != "Waiting: approval is missing" {
		t.Fatalf("status %q", got)
	}
	if !strings.Contains(log.String(), `"waiting":{"1":"approval is missing"}`) {
		t.Fatalf("log line %s", log.String())
	}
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
	checkMerged(t, h, "a")
	if s := h.statuses["b"]; s.State != forge.StatusFailure {
		t.Fatalf("status on the culprit's head: %+v", s)
	}
}

// A removal recorded while every report call fails is reported once reporting recovers, so
// the label does not stay on a PR the queue no longer batches.
func TestRemovalReportedAfterReportingRecovers(t *testing.T) {
	h, now := twoPRs(), t0
	h.failReport = true
	h.failed["m0+1+2"] = true
	h.verdict = func(head string) ([]string, []map[string]machine.TestResult) {
		return []string{"t"}, []map[string]machine.TestResult{{"t": machine.Pass}, {"t": machine.Pass}, {"t": machine.Fail}}
	}
	q := queue(h, nil, nil)
	run(t, q, &now, 30)
	if h.main != "m0+1" || !slices.ContainsFunc(h.changes, func(c machine.Change) bool { return c.ID == 2 }) {
		t.Fatalf("main %s, changes %v: want change 1 merged and change 2 excluded with its label on", h.main, h.changes)
	}
	h.failReport = false
	now = now.Add(time.Minute)
	if _, err := q.Tick(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(h.changes, func(c machine.Change) bool { return c.ID == 2 }) {
		t.Fatalf("change 2 still labeled after reporting recovered")
	}
	if !strings.Contains(h.comments[2], "Removed from the merge queue: broke [t]") {
		t.Fatalf("comment on change 2: %q", h.comments[2])
	}
}

// An excluded PR relabelled while its label time cannot be read (a truncated label history)
// keeps the new label: the queue cannot tell it from the label it removed.
func TestRelabelWithUnknownTimeKeepsLabel(t *testing.T) {
	h, now := twoPRs(), t0
	h.failReport = true
	h.failed["m0+1+2"] = true
	h.verdict = func(head string) ([]string, []map[string]machine.TestResult) {
		return []string{"t"}, []map[string]machine.TestResult{{"t": machine.Pass}, {"t": machine.Pass}, {"t": machine.Fail}}
	}
	q := queue(h, nil, nil)
	run(t, q, &now, 30)
	i := slices.IndexFunc(h.changes, func(c machine.Change) bool { return c.ID == 2 })
	if h.main != "m0+1" || i < 0 {
		t.Fatalf("main %s, changes %v: want change 1 merged and change 2 excluded with its label on", h.main, h.changes)
	}
	h.changes[i].LabeledAt = time.Time{}
	h.failReport = false
	now = now.Add(time.Minute)
	if _, err := q.Tick(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(h.changes, func(c machine.Change) bool { return c.ID == 2 }) {
		t.Fatalf("the queue removed a label whose time it could not read")
	}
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

// A record written at another record version, newer or older, resets the queue: the next tick
// builds a batch from the labeled pull requests, and the reason is in the queue issue.
func TestOtherVersionRecordResets(t *testing.T) {
	for _, version := range []string{"0", "99"} {
		h := twoPRs()
		if _, err := h.WriteRecord(context.Background(), []byte(`{"version": `+version+`, "phase": "testing"}`), "", "x"); err != nil {
			t.Fatal(err)
		}
		res, err := queue(h, nil, nil).Tick(context.Background(), t0)
		if err != nil || res.Phase != machine.Testing || h.builds != 1 || !strings.Contains(h.issue, "was reset") {
			t.Fatalf("version %s: result %+v err %v builds %d issue %q", version, res, err, h.builds, h.issue)
		}
	}
}

// A version 1 record, written before admissions existed, keeps its batch and exclusions. The
// labeled heads read on the next tick are admitted.
func TestVersionOneRecordLoads(t *testing.T) {
	rec, note := decode([]byte(`{"version": 1, "phase": "testing", "base": "m0", "members": [{"id": 1, "head": "a"}],
		"head": "m0+1", "commits": ["m0+1"], "excluded": {"2": {"head": "b", "at": "2026-01-01T00:00:00Z", "reason": "broke [t]"}}}`))
	if note != "" || rec.Phase != machine.Testing || len(rec.Members) != 1 || rec.Excluded[2].Reason != "broke [t]" || rec.Admitted != nil {
		t.Fatalf("record %+v, note %q", rec, note)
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

type replayCI struct {
	*fakeHub
	jobs       []ci.Job
	dispatched []string
}

func (c *replayCI) Runs(ctx context.Context, head string) (ci.Runs, error) {
	r, err := c.fakeHub.Runs(ctx, head)
	if r.State == machine.RunFailed {
		r.Failed = c.jobs
	}
	return r, err
}

func (c *replayCI) StartReplay(ctx context.Context, key, head string, commits []string, jobs []ci.Job) error {
	if !slices.Equal(jobs, c.jobs) || !slices.Equal(commits, []string{"m0", "m0+1", "m0+1+2"}) {
		return errors.New("expected all failed jobs at all three commits")
	}
	c.dispatched = append(c.dispatched, head)
	return c.fakeHub.StartReplay(ctx, key, head, commits, jobs)
}

func jobResults(middle, tip machine.TestResult) machine.JobResults {
	return machine.JobResults{Tests: []string{"test"}, Slots: []map[string]machine.TestResult{
		{"test": machine.Pass}, {"test": middle}, {"test": tip},
	}}
}

func TestFailureWithoutJobs(t *testing.T) {
	h, now := twoPRs(), t0
	h.failed["m0+1+2"] = true
	c := &replayCI{fakeHub: h}
	q := queue(h, nil, c)
	res := run(t, q, &now, 3)
	if !res.Idle || h.main != "m0" || len(c.dispatched) != 0 {
		t.Fatalf("result %+v, main %s, dispatched %v", res, h.main, c.dispatched)
	}
}

func TestReplayJobs(t *testing.T) {
	clear := jobResults(machine.Pass, machine.Pass)
	first := jobResults(machine.Fail, machine.Fail)
	second := jobResults(machine.Pass, machine.Fail)
	unclear := jobResults(machine.Pass, machine.NotFound)
	for _, tc := range []struct {
		name     string
		jobs     []machine.JobResults
		wantMain string
	}{
		{"both clear", []machine.JobResults{clear, clear}, "m0+1+2"},
		{"six flaky jobs clear together", []machine.JobResults{clear, clear, clear, clear, clear, clear}, "m0+1+2"},
		{"first job excludes only the culprit", []machine.JobResults{second, clear, clear, clear, clear, clear}, "m0+1"},
		{"earliest member across jobs", []machine.JobResults{second, first}, "m0+2"},
		{"undecided then clear", []machine.JobResults{unclear, clear}, "m0"},
		{"undecided cannot hide a culprit", []machine.JobResults{unclear, second}, "m0+1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, now := twoPRs(), t0
			h.failed["m0+1+2"] = true
			c := &replayCI{fakeHub: h}
			for _, name := range []string{"a", "b", "c", "d", "e", "f"}[:len(tc.jobs)] {
				c.jobs = append(c.jobs, ci.Job{Workflow: "checks", Name: name})
			}
			q := queue(h, nil, c)
			q.OrderReplayJobs = func(_ context.Context, jobs []ci.Job) ([]ci.Job, error) { return jobs, nil }
			q.ReadSlots = func(context.Context, string) ([]machine.JobResults, error) { return tc.jobs, nil }
			if res := run(t, q, &now, 2); res.Phase != machine.Replaying || h.main != "m0" {
				t.Fatalf("before replay: %+v, main %s", res, h.main)
			}
			res := run(t, q, &now, 20)
			if !res.Idle || h.main != tc.wantMain || !slices.Equal(c.dispatched, []string{"m0+1+2"}) {
				t.Fatalf("result %+v, main %s, dispatched %v", res, h.main, c.dispatched)
			}
		})
	}
}

func TestReplayMissingAnswers(t *testing.T) {
	const head = "m0+1+2"
	lost := ci.Job{Name: "lost"}
	unavailable := ci.Job{Workflow: "CI", Name: "unreported", Unavailable: true}
	clear := jobResults(machine.Pass, machine.Pass)
	missing := jobResults(machine.Absent, machine.Pass)
	broken := jobResults(machine.Pass, machine.Fail)
	for _, tc := range []struct {
		name         string
		jobs         []ci.Job
		results      []machine.JobResults
		passOnRetry  bool
		wantDispatch []string
		wantMain     string
	}{
		{"killed job passes on replay", []ci.Job{lost}, []machine.JobResults{clear}, false, []string{head}, head},
		{"missing slot answers on second attempt", []ci.Job{lost}, []machine.JobResults{missing}, true, []string{head, head + "-a2"}, head},
		{"three empty answers end undecided", []ci.Job{lost}, nil, false, []string{head, head + "-a2", head + "-a3"}, "m0"},
		{"missing answers do not hide a culprit", []ci.Job{lost, {Name: "broken"}}, []machine.JobResults{missing, broken}, false, []string{head}, "m0+1"},
		{"job without any report ends undecided", []ci.Job{unavailable}, nil, false, []string{head}, "m0"},
		{"only unavailable job missing", []ci.Job{lost, unavailable}, []machine.JobResults{clear, missing}, false, []string{head}, "m0"},
		{"available job missing", []ci.Job{unavailable, lost}, []machine.JobResults{missing, missing}, false, []string{head, head + "-a2", head + "-a3"}, "m0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, now := twoPRs(), t0
			h.failed[head] = true
			c := &replayCI{fakeHub: h, jobs: tc.jobs}
			q := queue(h, nil, c)
			q.OrderReplayJobs = func(_ context.Context, jobs []ci.Job) ([]ci.Job, error) { return jobs, nil }
			var attempts []string
			q.ReadSlots = func(_ context.Context, id string) ([]machine.JobResults, error) {
				attempts = append(attempts, id)
				if tc.passOnRetry && id == head+"-a2" {
					return []machine.JobResults{clear}, nil
				}
				return tc.results, nil
			}
			res := run(t, q, &now, 25)
			if !res.Idle || h.main != tc.wantMain || !slices.Equal(attempts, tc.wantDispatch) || !slices.Equal(c.dispatched, tc.wantDispatch) {
				t.Fatalf("result %+v, main %s, dispatched %v, observed %v", res, h.main, c.dispatched, attempts)
			}
			for _, id := range []int{1, 2} {
				if got, want := strings.Contains(h.comments[id], "No start or finish report for CI/unreported"), slices.Contains(tc.jobs, unavailable); got != want {
					t.Fatalf("PR %d missing report notice = %t, want %t: %q", id, got, want, h.comments[id])
				}
			}
		})
	}
}

func TestInFlightReplayRound(t *testing.T) {
	h, now := twoPRs(), t0
	data := []byte(`{"version":1,"phase":"replaying","base":"m0","head":"m0+1+2",
		"key":"aaaaaaaaaaaaaaaa","commits":["m0+1","m0+1+2"],
		"members":[{"id":1,"head":"a"},{"id":2,"head":"b"}],
		"deadline":"2026-01-01T00:30:00Z","replay_round":1,"replay_unclear":true,
		"replay_jobs":[{"name":"a"},{"name":"b"}]}`)
	if _, err := h.WriteRecord(t.Context(), data, "", "replaying"); err != nil {
		t.Fatal(err)
	}
	h.replays["m0+1+2-r2"] = true
	c := &replayCI{fakeHub: h, jobs: []ci.Job{{Name: "a"}, {Name: "b"}}}
	q := queue(h, nil, c)
	q.ReadSlots = func(context.Context, string) ([]machine.JobResults, error) {
		return []machine.JobResults{jobResults(machine.Pass, machine.NotFound), jobResults(machine.Pass, machine.Pass)}, nil
	}
	res := run(t, q, &now, 10)
	if !res.Idle || h.main != "m0" || h.builds != 0 || !slices.Equal(c.dispatched, []string{"m0+1+2"}) || len(h.changes) != 0 {
		t.Fatalf("result %+v, main %s, dispatched %v, changes %v", res, h.main, c.dispatched, h.changes)
	}
}

// A push to a member mid-batch removes that PR and its label; the other member is batched again.
func TestPushMidBatchRemovesThePR(t *testing.T) {
	h, now := twoPRs(), t0
	q := queue(h, nil, nil)
	if res := run(t, q, &now, 1); res.Phase != machine.Testing {
		t.Fatalf("initial batch: %+v", res)
	}
	h.changes[0].Head = "a-new"
	if res := run(t, q, &now, 1); res.Phase != machine.Idle || h.main != "m0" {
		t.Fatalf("pushed batch did not end: main %s, result %+v", h.main, res)
	}
	if slices.ContainsFunc(h.changes, func(c machine.Change) bool { return c.ID == 1 }) {
		t.Fatalf("change 1 still labeled after a push mid-batch: %v", h.changes)
	}
	if !strings.Contains(h.comments[1], "Removed from the merge queue: pushed after it was labeled") {
		t.Fatalf("comment on change 1: %q", h.comments[1])
	}
	if !slices.ContainsFunc(h.changes, func(c machine.Change) bool { return c.ID == 2 }) {
		t.Fatal("change 2 lost its label")
	}
	if res := run(t, q, &now, 20); !res.Idle || h.main != "m0+2" {
		t.Fatalf("change 2 did not land alone: main %s, result %+v", h.main, res)
	}
	checkMain(t, h)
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
			got, note := decode(h.records[h.state])
			if note != "" || got.Phase != machine.Idle || got.Excluded[1].Head != "a" || got.Excluded[2].Reason != "prior" || h.main != rec.Base {
				t.Fatalf("after deadline: %+v, %q", got, note)
			}
		})
	}
}

type unreadFirst struct{ *fakeHub }

func (f unreadFirst) Readiness(ctx context.Context, m machine.Member) (forge.Checks, error) {
	if m.ID == 1 {
		return forge.Checks{}, errors.New("unavailable checks")
	}
	return f.fakeHub.Readiness(ctx, m)
}

func TestReadinessWalk(t *testing.T) {
	for _, fill := range []bool{false, true} {
		h := newHub()
		for i := 25; i >= 1; i-- {
			r := machine.Readiness{State: machine.Pending}
			if i == 2 {
				r = machine.Readiness{State: machine.Red, Reason: "lint failed"}
			}
			if i == 8 || (fill && i == 12) || i > 20 {
				r.State = machine.Ready
			}
			h.changes = append(h.changes, machine.Change{ID: i, Head: fmt.Sprint(i), LabeledAt: t0.Add(time.Duration(i) * time.Second), Readiness: r})
		}
		q := queue(h, unreadFirst{h}, nil)
		var log strings.Builder
		q.Log = &log
		if _, err := q.Tick(t.Context(), t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		want, reads := []machine.Member{{ID: 8, Head: "8"}}, 20
		if fill {
			want = append(want, machine.Member{ID: 12, Head: "12"})
			reads = 12
		}
		rec, _ := decode(h.records[h.state])
		if !slices.Equal(rec.Members, want) || len(rec.Excluded) != 1 || rec.Excluded[2].Reason != "lint failed" {
			t.Fatalf("record %+v", rec)
		}
		if !strings.Contains(log.String(), "unavailable checks") || strings.Count(strings.Join(h.calls, "\n"), "Readiness")+1 != reads {
			t.Fatalf("calls %v log %s", h.calls, log.String())
		}
		if len(h.statuses) != reads-1 || h.statuses["1"].State != "" || h.statuses["21"].State != "" {
			t.Fatalf("statuses %+v", h.statuses)
		}
	}
}

func TestActiveTickSkipsReadiness(t *testing.T) {
	for _, phase := range []machine.Phase{machine.Testing, machine.Replaying, machine.Publishing} {
		h := twoPRs()
		q := queue(h, nil, nil)
		rec := machine.Record{Version: machine.Version, Phase: phase, Base: "m0", Members: []machine.Member{{ID: 1, Head: "a"}}, Key: "key", Head: "m0+1", Commits: []string{"m0+1"}, Deadline: t0.Add(time.Hour)}
		data, err := encode(rec, "test")
		if err != nil {
			t.Fatal(err)
		}
		h.state = "record"
		h.records[h.state] = data
		if _, err := q.Tick(t.Context(), t0); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.Join(h.calls, "\n"), "Readiness") || h.statuses["b"].State != "" {
			t.Fatalf("%s: %v %v", phase, h.calls, h.statuses)
		}
	}
}

func TestReturningMemberStatus(t *testing.T) {
	h := twoPRs()
	q := queue(h, nil, nil)
	now := t0
	run(t, q, &now, 1)
	h.push("person", "src/person.go")
	run(t, q, &now, 1)
	for _, head := range []string{"a", "b"} {
		if got := h.statuses[head]; got.Description != "Queued" || got.URL != "" {
			t.Fatalf("stale batch status on %s: %+v", head, got)
		}
	}
}
