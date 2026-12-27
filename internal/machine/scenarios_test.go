package machine

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// Each scenario drives Step tick by tick and states the phases the queue passes through
// and how it ends. The table in DESIGN.md is this file.

type tick struct {
	build      *Build
	runs       RunState
	noJobs     bool
	replay     RunState
	verdict    *Verdict
	wait       time.Duration // added before this tick; default one minute
	lands      bool          // the previous fast-forward moved main
	unlabel    int           // this PR loses the queue label before this tick
	push       int           // this PR pushed a new head before this tick
	relabel    int           // this PR's label was removed and added again before this tick
	readFailed bool          // this tick's reads of the queue fail
	unknownAt  int           // this PR's label time reads as unknown on this tick
	staleAt    int           // this PR's label time reads an hour earlier on this tick
	mainMove   bool          // a person pushed to main before this tick
	botAfter   bool          // a bot committed on top of the landed fast-forward before this tick
	pin        bool          // a commit touching only ignored paths landed on main before this tick
	cand       *CandidateResult
	behind     bool // main reads as the tested base, an ancestor of the candidate's base
	noEffect   bool // this tick must return no effect
}

type scenario struct {
	name   string
	ticks  []tick
	phases string // phases after each tick
	merged bool
	out    map[int]string // excluded PRs and the start of the reason

	members  []Member       // expected members at the final tick, when specified
	outHeads map[int]string // expected heads of specific exclusions
}

var passed, failed = RunPassed, RunFailed

func built() *Build { return &Build{Head: "batch", Commits: []string{"batch.1", "batch"}} }

func rebuilt() *CandidateResult {
	return &CandidateResult{Head: "cand", Commits: []string{"cand.1", "cand"}}
}

var scenarios = []scenario{
	{name: "batch passes", phases: "building testing testing publishing idle", merged: true,
		out:   map[int]string{1: "merged", 2: "merged"},
		ticks: []tick{{}, {build: built()}, {runs: RunRunning}, {runs: passed}, {lands: true}}},
	{name: "change 2 breaks a test", phases: "building testing replaying replaying idle building",
		out:   map[int]string{2: "broke"},
		ticks: []tick{{}, {build: built()}, {runs: failed}, {replay: RunRunning}, {verdict: &Verdict{Kind: VerdictCulprit, Culprit: 2}}, {}}},
	{name: "failure is flaky or already on main", phases: "building testing replaying publishing idle", merged: true,
		out:   map[int]string{1: "merged", 2: "merged"},
		ticks: []tick{{}, {build: built()}, {runs: failed}, {verdict: &Verdict{Kind: VerdictMerge}}, {lands: true}}},
	{name: "batch fails without a job to replay", phases: "building testing idle building",
		members: []Member{{3, "c"}},
		out:     map[int]string{1: "the required runs did not finish", 2: "the required runs did not finish"},
		ticks:   []tick{{}, {build: built()}, {runs: failed, noJobs: true, noEffect: true}, {}}},
	{name: "required runs never start", phases: "building testing testing testing idle",
		out:   map[int]string{1: "the required runs", 2: "the required runs"},
		ticks: []tick{{}, {build: built()}, {}, {}, {wait: time.Hour}}},
	{name: "no required run starts on the batch branch", phases: "building testing testing idle",
		out:   map[int]string{1: "no required run started", 2: "no required run started"},
		ticks: []tick{{}, {build: built()}, {runs: RunNone}, {runs: RunNone, wait: 6 * time.Minute}}},
	{name: "the runs cannot be read for a while", phases: "building testing testing testing testing",
		ticks: []tick{{}, {build: built()}, {runs: RunUnknown}, {runs: RunUnknown, wait: 6 * time.Minute}, {runs: RunRunning}}},
	{name: "runners lost, runs never finish", phases: "building testing testing idle",
		out:   map[int]string{1: "the required runs", 2: "the required runs"},
		ticks: []tick{{}, {build: built()}, {runs: RunRunning}, {runs: RunRunning, wait: time.Hour}}},
	{name: "replay crashes without a verdict", phases: "building testing replaying idle",
		out:   map[int]string{1: "the replay finished", 2: "the replay finished"},
		ticks: []tick{{}, {build: built()}, {runs: failed}, {replay: failed}}},
	{name: "replay blames a change outside the batch", phases: "building testing replaying idle",
		out:   map[int]string{1: "the replay did not", 2: "the replay did not"},
		ticks: []tick{{}, {build: built()}, {runs: failed}, {verdict: &Verdict{Kind: VerdictCulprit, Culprit: 99}}}},
	{name: "change 2 conflicts", phases: "building idle building", out: map[int]string{2: "conflicts"},
		ticks: []tick{{}, {build: &Build{Conflict: 2}}, {}}},
	{name: "change 2 is already on main", phases: "building idle building", out: map[int]string{2: "already on main"},
		ticks: []tick{{}, {build: &Build{AlreadyMerged: 2}}, {}}},
	{name: "GitHub refuses the batch push", phases: "building building idle",
		out:   map[int]string{1: "the batch could not", 2: "the batch could not"},
		ticks: []tick{{}, {}, {wait: time.Hour}}},
	{name: "a person pushes to main mid-batch", phases: "building testing idle building",
		ticks: []tick{{}, {build: built()}, {mainMove: true}, {}}},
	{name: "an author pushes mid-batch", phases: "building testing idle building",
		out: map[int]string{1: "pushed after it was labeled"}, outHeads: map[int]string{1: "a'"},
		members: []Member{{2, "b"}, {3, "c"}},
		ticks:   []tick{{}, {build: built()}, {push: 1}, {}}},
	{name: "an author pushes while the batch is built", phases: "building idle building",
		out: map[int]string{2: "pushed after it was labeled"}, outHeads: map[int]string{2: "b'"},
		ticks: []tick{{}, {push: 2}, {}}},
	{name: "an author pushes during replay", phases: "building testing replaying idle",
		out: map[int]string{2: "pushed after it was labeled"}, outHeads: map[int]string{2: "b'"},
		ticks: []tick{{}, {build: built()}, {runs: failed}, {push: 2, verdict: &Verdict{Kind: VerdictCulprit, Culprit: 2}}}},
	{name: "an author pushes before the fast-forward", phases: "building testing publishing idle",
		out: map[int]string{1: "pushed after it was labeled"}, outHeads: map[int]string{1: "a'"},
		ticks: []tick{{}, {build: built()}, {runs: passed}, {push: 1}}},
	{name: "an unlabeled member is not excluded", phases: "building testing idle",
		ticks: []tick{{}, {build: built()}, {unlabel: 1}}},
	{name: "a push to a PR waiting for a batch", phases: "building testing testing",
		out: map[int]string{3: "pushed after it was labeled"}, outHeads: map[int]string{3: "c'"},
		ticks: []tick{{}, {build: built()}, {push: 3, runs: RunRunning}}},
	{name: "a second push does not bring a pushed PR back", phases: "building testing idle building",
		out: map[int]string{1: "pushed after it was labeled"}, members: []Member{{2, "b"}, {3, "c"}},
		ticks: []tick{{}, {build: built()}, {push: 1}, {push: 1}}},
	{name: "a relabel after a push admits the new head at the back of the queue", phases: "building idle building",
		members: []Member{{2, "b"}, {3, "c"}},
		ticks:   []tick{{}, {push: 1, relabel: 1}, {}}},
	{name: "a PR pushed during failed reads stays out after the deadline", phases: "building testing idle building",
		out: map[int]string{1: "pushed after it was labeled", 2: "deadline expired"}, members: []Member{{3, "c"}},
		ticks: []tick{{}, {build: built()}, {push: 1, wait: time.Hour, readFailed: true}, {}}},
	{name: "an unknown label time does not admit a pushed head", phases: "building testing idle building",
		out: map[int]string{1: "pushed after it was labeled"}, members: []Member{{2, "b"}, {3, "c"}},
		ticks: []tick{{}, {build: built()}, {push: 1, unknownAt: 1}, {}}},
	{name: "an older label time does not admit a pushed head", phases: "building testing idle building",
		out: map[int]string{1: "pushed after it was labeled"}, members: []Member{{2, "b"}, {3, "c"}},
		ticks: []tick{{}, {build: built()}, {push: 1, staleAt: 1}, {}}},
	{name: "a PR whose label time was never read is not batched", phases: "building building",
		members: []Member{{2, "b"}, {3, "c"}},
		ticks:   []tick{{unknownAt: 1}, {unknownAt: 1}}},
	{name: "a culprit verdict holds when another member was pushed", phases: "building testing replaying idle",
		out:   map[int]string{1: "pushed after it was labeled", 2: "broke"},
		ticks: []tick{{}, {build: built()}, {runs: failed}, {push: 1, verdict: &Verdict{Kind: VerdictCulprit, Culprit: 2}}}},
	{name: "fast-forward refused, main unmoved", phases: "building testing publishing publishing idle",
		out:   map[int]string{1: "main could not", 2: "main could not"},
		ticks: []tick{{}, {build: built()}, {runs: passed}, {}, {wait: time.Hour}}},
	{name: "a bot commits on top of the fast-forward before the next tick", phases: "building testing publishing idle",
		merged: true, out: map[int]string{1: "merged", 2: "merged"},
		ticks: []tick{{}, {build: built()}, {runs: passed}, {lands: true, botAfter: true}}},
	{name: "author pushes as the fast-forward lands", phases: "building testing publishing idle building",
		merged: true, out: map[int]string{1: "pushed after it was labeled", 2: "merged"},
		ticks: []tick{{}, {build: built()}, {runs: passed}, {lands: true, push: 1}, {}}},

	// [ignore] paths
	{name: "ignored-path commit on main during testing keeps the batch", phases: "building testing testing testing",
		ticks: []tick{{}, {build: built()}, {pin: true, runs: RunRunning}, {runs: RunRunning}}},
	{name: "a person pushes after an ignored-path commit", phases: "building testing testing idle",
		ticks: []tick{{}, {build: built()}, {pin: true, runs: RunRunning}, {mainMove: true}}},
	{name: "pass after an ignored-path commit publishes the rebuild", phases: "building testing publishing publishing idle",
		merged: true, out: map[int]string{1: "merged", 2: "merged"},
		ticks: []tick{{}, {build: built()}, {pin: true, runs: passed}, {cand: rebuilt()}, {lands: true}}},
	{name: "merge mode sees a PR disappear from the queue after the rebuild lands", phases: "building testing publishing publishing idle",
		merged: true, out: map[int]string{2: "merged"},
		ticks: []tick{{}, {build: built()}, {pin: true, runs: passed}, {cand: rebuilt()}, {lands: true, unlabel: 1}}},
	{name: "rejected rebuild drops the batch", phases: "building testing publishing idle building",
		ticks: []tick{{}, {build: built()}, {pin: true, runs: passed}, {cand: &CandidateResult{Rejected: "src/x.go differs from the tested tree"}}, {}}},
	{name: "main read behind takes no effect", phases: "building testing publishing publishing publishing publishing idle",
		merged: true, out: map[int]string{1: "merged", 2: "merged"},
		ticks: []tick{{}, {build: built()}, {pin: true, runs: passed}, {cand: rebuilt()}, {behind: true, noEffect: true}, {}, {lands: true}}},
	{name: "ignored-path commit during replay keeps replaying the tested head", phases: "building testing replaying replaying publishing publishing idle",
		merged: true, out: map[int]string{1: "merged", 2: "merged"},
		ticks: []tick{{}, {build: built()}, {runs: failed}, {pin: true, replay: RunRunning}, {verdict: &Verdict{Kind: VerdictMerge}}, {cand: rebuilt()}, {lands: true}}},
	{name: "ignored-path commit during publishing rebuilds", phases: "building testing publishing publishing publishing idle",
		merged: true, out: map[int]string{1: "merged", 2: "merged"},
		ticks: []tick{{}, {build: built()}, {runs: passed}, {pin: true}, {cand: rebuilt()}, {lands: true}}},
	{name: "a bot commits on top of the landed rebuild", phases: "building testing publishing publishing idle",
		merged: true, out: map[int]string{1: "merged", 2: "merged"},
		ticks: []tick{{}, {build: built()}, {pin: true, runs: passed}, {cand: rebuilt()}, {lands: true, botAfter: true}}},
}

func TestScenarios(t *testing.T) {
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			now, main := t0, "m"
			changes := []Change{{1, "a", t0.Add(-3 * time.Minute), Readiness{State: Ready}}, {2, "b", t0.Add(-2 * time.Minute), Readiness{State: Ready}}, {3, "c", t0.Add(-time.Minute), Readiness{State: Ready}}}
			rec := Record{Phase: Idle}
			var phases []string
			var last Effect
			merged := false
			for _, tk := range sc.ticks {
				now = now.Add(max(tk.wait, time.Minute))
				if tk.lands && last.Kind == FastForward && main == last.Base {
					main, merged = last.Head, true
				}
				if tk.mainMove {
					main += "+person"
				}
				if tk.botAfter {
					main += "+bot"
				}
				if tk.pin {
					main += "+pin"
				}
				if tk.push != 0 {
					changes[tk.push-1].Head += "'"
				}
				if tk.relabel != 0 {
					changes[tk.relabel-1].LabeledAt = now.Add(-time.Second)
				}
				if tk.unlabel != 0 {
					changes = slices.DeleteFunc(changes, func(c Change) bool { return c.ID == tk.unlabel })
				}
				obs := Observation{Now: now, Main: main, Changes: changes, Build: tk.build, Runs: tk.runs, Replay: tk.replay, Verdict: tk.verdict}
				obs.NoFailedJobs = tk.noJobs
				if tk.verdict != nil {
					obs.Replay = RunPassed
				}
				if tk.unknownAt != 0 {
					obs.Changes = slices.Clone(changes)
					obs.Changes[tk.unknownAt-1].LabeledAt = time.Time{}
				}
				if tk.staleAt != 0 {
					obs.Changes = slices.Clone(changes)
					obs.Changes[tk.staleAt-1].LabeledAt = changes[tk.staleAt-1].LabeledAt.Add(-time.Hour)
				}
				if tk.readFailed {
					obs = Observation{Now: now, ReadFailed: true}
				}
				_, head := target(rec)
				obs.Landed = rec.Phase == Publishing && strings.HasPrefix(main, head+"+")
				// main's change since the tested base is ignorable when it is only pin commits.
				rest, ok := strings.CutPrefix(main, rec.Base)
				obs.MainIgnorable = rec.Base != "" && ok && rest != "" && strings.ReplaceAll(rest, "+pin", "") == ""
				if tk.behind {
					obs.Main, obs.MainBehind, obs.MainIgnorable = rec.Base, true, false
				}
				if c := tk.cand; c != nil {
					c.Base = main
					obs.Candidate = c
				}
				rec, last, _ = Step(rec, obs, Config{MaxBatch: 2, StartLimit: 5 * time.Minute, BatchTimeout: 30 * time.Minute, ReplayLimit: 30 * time.Minute, PublishLimit: 5 * time.Minute})
				phases = append(phases, string(rec.Phase))
				if tk.noEffect && last.Kind != None {
					t.Fatalf("effect %s, want none", last.Kind)
				}
				// The tested values are never rewritten; a rebuild is stored beside them.
				if rec.Head != "" && rec.Head != "batch" || len(rec.Commits) > 0 && rec.Commits[0] != "batch.1" {
					t.Fatalf("tested head rewritten: %+v", rec)
				}
				if last.Kind == StartReplay && last.Head != "batch" {
					t.Fatalf("replay started on %s, not the tested head", last.Head)
				}
			}
			if sc.members != nil && !slices.Equal(rec.Members, sc.members) {
				t.Errorf("members %v, want %v", rec.Members, sc.members)
			}
			for id, head := range sc.outHeads {
				if got := rec.Excluded[id].Head; got != head {
					t.Errorf("PR %d excluded at %q, want %q", id, got, head)
				}
			}
			if got := strings.Join(phases, " "); got != sc.phases {
				t.Errorf("phases %q, want %q", got, sc.phases)
			}
			if merged != sc.merged {
				t.Errorf("merged %v, want %v", merged, sc.merged)
			}
			if len(rec.Excluded) != len(sc.out) {
				t.Errorf("excluded %v, want %v", rec.Excluded, sc.out)
			}
			for id, reason := range sc.out {
				if !strings.HasPrefix(rec.Excluded[id].Reason, reason) {
					t.Errorf("PR %d excluded for %q, want %q", id, rec.Excluded[id].Reason, reason)
				}
			}
		})
	}
}

func TestJudge(t *testing.T) {
	members := []Member{{1, "a"}, {2, "b"}, {3, "c"}, {4, "d"}}
	r := func(results ...string) []map[string]TestResult {
		var slots []map[string]TestResult
		for _, s := range results {
			slot := map[string]TestResult{}
			for i, c := range s {
				slot[fmt.Sprintf("t%d", i)] = map[rune]TestResult{'P': Pass, 'F': Fail, '-': Absent, 'N': NotFound}[c]
			}
			slots = append(slots, slot)
		}
		return slots
	}
	cases := []struct {
		name       string
		mainFailed bool
		tests      []string
		slots      []map[string]TestResult
		want       Verdict
	}{
		{"fails from change 2", false, []string{"t0"}, r("P", "P", "F", "F"), Verdict{Kind: VerdictCulprit, Culprit: 2}},
		{"change 2 adds a broken test", false, []string{"t0"}, r("N", "N", "F", "F"), Verdict{Kind: VerdictCulprit, Culprit: 2}},
		{"killed rerun at a middle slot", false, []string{"t0"}, r("P", "-", "F", "F"), Verdict{Kind: VerdictUndecided, Missing: true}},
		{"test not found at the tip", false, []string{"t0"}, r("P", "P", "P", "N"), Verdict{Kind: VerdictUndecided}},
		{"already failing on main", true, []string{"t0"}, r("F", "F", "F", "F"), Verdict{Kind: VerdictMerge}},
		{"main fixed by change 1", true, []string{"t0"}, r("F", "P", "P", "P"), Verdict{Kind: VerdictMerge}},
		{"flaky", false, []string{"t0"}, r("P", "P", "P", "P"), Verdict{Kind: VerdictMerge}},
		{"job A flaky, job B broken by change 3", false, []string{"t0", "t1"}, r("PP", "PP", "PP", "PF"), Verdict{Kind: VerdictCulprit, Culprit: 3}},
		{"main red and change 1 breaks another test", true, []string{"t0", "t1"}, r("FP", "FF", "FF", "FF"), Verdict{Kind: VerdictCulprit, Culprit: 1}},
		{"earliest suspect wins", false, []string{"t0", "t1"}, r("PP", "PP", "FP", "FF"), Verdict{Kind: VerdictCulprit, Culprit: 2}},
		{"fails then passes", false, []string{"t0"}, r("P", "F", "P", "F"), Verdict{Kind: VerdictCulprit, Culprit: 3}},
		{"early flake with passing tip", false, []string{"t0"}, r("P", "F", "P", "P"), Verdict{Kind: VerdictMerge}},
		{"change 4 fixes change 2", false, []string{"t0"}, r("P", "P", "F", "F", "P"), Verdict{Kind: VerdictMerge}},
		{"early flake then sustained failure", false, []string{"t0"}, r("P", "F", "P", "F", "F"), Verdict{Kind: VerdictCulprit, Culprit: 3}},
		{"missing answer with passing tip", false, []string{"t0"}, r("P", "-", "P", "P"), Verdict{Kind: VerdictUndecided, Missing: true}},
		{"unreliable main replay with passing tip", false, []string{"t0"}, r("F", "P", "P", "P"), Verdict{Kind: VerdictUndecided}},
		{"absent at the tip", false, []string{"t0"}, r("P", "P", "P", "-"), Verdict{Kind: VerdictUndecided, Missing: true}},
		{"a slot never reported", false, []string{"t0"}, append(r("P", "P", "F"), nil), Verdict{Kind: VerdictUndecided, Missing: true}},
		{"no failing tests reported", false, nil, r("", "", "", ""), Verdict{Kind: VerdictUndecided, Missing: true}},
		{"fails at main in the replay while main passed", false, []string{"t0"}, r("F", "F", "F", "F"), Verdict{Kind: VerdictUndecided}},
		{"rerun broken everywhere, main green", false, []string{"t0", "t1"}, r("FF", "FF", "FF", "FF"), Verdict{Kind: VerdictUndecided}},
	}
	for _, c := range cases {
		got := Judge(c.tests, c.slots, members[:len(c.slots)-1], c.mainFailed)
		if got.Kind != c.want.Kind || got.Culprit != c.want.Culprit || got.Missing != c.want.Missing {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestExclusionReasons(t *testing.T) {
	cfg := Config{StartLimit: 2 * time.Minute, BatchTimeout: 15 * time.Minute, ReplayLimit: 9 * time.Minute, PublishLimit: time.Minute}
	now := time.Unix(10000, 0)
	undecidedVerdict := &Verdict{Kind: VerdictUndecided, Missing: true}
	for _, tc := range []struct {
		name      string
		phase     Phase
		remaining time.Duration
		obs       Observation
		want      string
	}{
		{"build", Building, -time.Second, Observation{}, "start_limit=2m0s"},
		{"no run", Testing, 10 * time.Minute, Observation{Runs: RunNone}, "start_limit=2m0s"},
		{"batch", Testing, -time.Second, Observation{Runs: RunRunning}, "batch_timeout=15m0s"},
		{"no replay", Replaying, -time.Second, Observation{Replay: RunNone}, "replay_limit=9m0s"},
		{"partial replay", Replaying, -time.Second, Observation{Replay: RunRunning, Verdict: undecidedVerdict}, "replay_limit=9m0s"},
		{"read failed", Replaying, -time.Second, Observation{ReadFailed: true}, "replay_limit=9m0s"},
		{"completed replay", Replaying, time.Minute, Observation{Replay: RunFailed, Verdict: undecidedVerdict}, "did not identify a culprit"},
		{"publish", Publishing, -time.Second, Observation{}, "publish_limit=1m0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := Record{Phase: tc.phase, Base: "main", Head: "batch", Deadline: now.Add(tc.remaining), Members: []Member{{ID: 1, Head: "a"}}}
			if tc.phase == Replaying {
				rec.ReplayRetry = MaxReplayAttempts - 1
				rec.ReplayJobs = []ReplayJob{{Name: "unit", Unavailable: true}, {Name: "reported"}, {Name: "integration", Unavailable: true}}
			}
			obs := tc.obs
			obs.Main, obs.Now, obs.Changes = "main", now, []Change{{ID: 1, Head: "a"}}
			next, effect, why := Step(rec, obs, cfg)
			why = next.ExplainExclusions(rec, obs, cfg, why)
			if next.Phase != Idle || effect.Kind != None || next.Excluded[1].Reason != why || !strings.Contains(why, tc.want) {
				t.Fatalf("expected exclusion with %q, got %+v, %+v, %q", tc.want, next, effect, why)
			}
			if tc.phase == Replaying && (!strings.Contains(why, "No start or finish report for unit, integration") || strings.Contains(why, "reported") || (tc.remaining > 0 && strings.Contains(why, "replay_limit"))) {
				t.Fatalf("unexpected reason %q", why)
			}
		})
	}
}
