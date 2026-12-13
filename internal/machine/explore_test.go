package machine

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// The explorer builds every state the queue can reach with three labelled PRs, a batch of
// at most two, and an adversary that picks every observation each tick: builds that never
// land or conflict, runs that never start or never finish, replays that crash or return
// any verdict (including a culprit outside the batch), fast-forwards that are refused,
// and authors and humans who push, unlabel, relabel or move main mid-batch. Time advances
// one minute per tick or jumps past every deadline.
//
// It checks, on every transition:
//   - main only moves to a batch head, by fast-forward from the batch's base, after the
//     required runs passed or the replay found no culprit;
//   - no PR is published twice at the same head, even when main moves on top of a
//     fast-forward before the queue sees it land;
//   - every non-idle record has members, a key and a deadline in the future;
// and on the whole graph:
//   - it has no cycle, so every path ends; the only state that repeats is an idle queue
//     with nothing to batch;
//   - every state with no external event left reaches that idle state.

// Two-minute limits keep the graph small: a phase can be observed at 2, 1 and 0 minutes
// left and past its deadline, which covers waiting, the last tick and expiry.
var cfg = Config{MaxBatch: 2, StartLimit: time.Minute, BatchTimeout: 2 * time.Minute,
	ReplayLimit: 2 * time.Minute, PublishLimit: 2 * time.Minute}

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const prs = 3

type world struct {
	rec        Record
	now        time.Time
	main       string
	heads      [prs]string
	labelled   [prs]bool
	labelledAt [prs]time.Time
	merged     [prs]bool   // squash mode keeps merged PRs open and labelled: the worst case
	published  [prs]string // the head each PR was last published at
	pushes     int         // external events left of each kind
	unlabels   int
	relabels   int
	mainMoves  int
}

func (w world) changes() []Change {
	var out []Change
	for i := range prs {
		if w.labelled[i] {
			out = append(out, Change{ID: i + 1, Head: w.heads[i], LabelledAt: w.labelledAt[i], Ready: true})
		}
	}
	return out
}

// key is the state identity: everything Step can tell apart, with times reduced to what
// Step compares.
func (w world) key() string {
	var b strings.Builder
	r := w.rec
	remaining := "-"
	if r.Phase != Idle {
		remaining = fmt.Sprint(max(-1, int(r.Deadline.Sub(w.now)/time.Minute)))
	}
	fmt.Fprintf(&b, "%s|%s|%v|%s|%s|%s|%v|%v|%v|%v|", r.Phase, r.Base, r.Members, r.Head, remaining, w.main, w.heads, w.labelled, w.merged, w.published)
	for i := range prs {
		if ex, ok := r.Excluded[i+1]; ok {
			fmt.Fprintf(&b, "x%d:%s:%s:%v,", i+1, ex.Head, ex.Reason, w.labelledAt[i].After(ex.At))
		}
	}
	fmt.Fprintf(&b, "|%d%d%d%d", w.pushes, w.unlabels, w.relabels, w.mainMoves)
	return b.String()
}

// observations lists every observation the adversary may present in w's phase.
func observations(w world) []Observation {
	base := Observation{Now: w.now, Main: w.main, Changes: w.changes(),
		Landed: w.rec.Phase == Publishing && strings.HasPrefix(w.main, w.rec.Head+"+")}
	var out []Observation
	switch w.rec.Phase {
	case Building:
		out = append(out, base)
		o := base
		// Results here are chosen by the adversary, never looked up by head, so heads are named
		// by base and members alone; a name per attempt would only multiply equal states.
		head := "h" + BatchKey(w.rec.Base, w.rec.Members, time.Time{})[:6]
		var commits []string
		for i := range w.rec.Members {
			commits = append(commits, fmt.Sprintf("%s.%d", head, i))
		}
		commits[len(commits)-1] = head
		o.Build = &Build{Head: head, Commits: commits}
		out = append(out, o)
		o = base
		o.Build = &Build{Head: head} // a build result without the member commits
		out = append(out, o)
		for _, id := range append(ids(w.rec.Members), 99) {
			o := base
			o.Build = &Build{Conflict: id}
			out = append(out, o)
			o = base
			o.Build = &Build{AlreadyMerged: id}
			out = append(out, o)
		}
	case Testing:
		for _, r := range []RunState{RunUnknown, RunNone, RunRunning, RunPassed, RunFailed} {
			o := base
			o.Runs = r
			out = append(out, o)
		}
	case Replaying:
		for _, r := range []RunState{RunUnknown, RunNone, RunRunning, RunFailed} {
			o := base
			o.Replay = r
			out = append(out, o)
		}
		verdicts := []Verdict{{Kind: VerdictMerge}, {Kind: VerdictUndecided}, {Kind: VerdictCulprit, Culprit: 99}}
		for _, id := range ids(w.rec.Members) {
			verdicts = append(verdicts, Verdict{Kind: VerdictCulprit, Culprit: id, Tests: []string{"t"}})
		}
		for _, v := range verdicts {
			o := base
			o.Replay, o.Verdict = RunPassed, &v
			out = append(out, o)
		}
	default:
		out = append(out, base)
	}
	return out
}

// externals lists every event outside the queue that may happen before the next tick.
func externals(w world) []world {
	out := []world{w}
	for i := range prs {
		if w.pushes > 0 && w.labelled[i] {
			n := w
			n.pushes--
			n.heads[i] += "'"
			out = append(out, n)
		}
		if w.unlabels > 0 && w.labelled[i] {
			n := w
			n.unlabels--
			n.labelled[i] = false
			out = append(out, n)
		}
		if w.relabels > 0 && !w.merged[i] {
			n := w
			n.relabels--
			n.labelled[i], n.labelledAt[i] = true, w.now
			out = append(out, n)
		}
	}
	if w.mainMoves > 0 {
		n := w
		n.mainMoves--
		n.main += "+human"
		out = append(out, n)
	}
	return out
}

type graph struct {
	ids    map[string]int32
	states []world
	keys   []string
	edges  [][]int32
}

func (g *graph) id(w world) (int32, bool) {
	k := w.key()
	if id, ok := g.ids[k]; ok {
		return id, false
	}
	id := int32(len(g.states))
	g.ids[k] = id
	g.states, g.keys, g.edges = append(g.states, w), append(g.keys, k), append(g.edges, nil)
	return id, true
}

func explore(t *testing.T, start world) *graph {
	g := &graph{ids: map[string]int32{}}
	first, _ := g.id(start)
	queue := []int32{first}
	for len(queue) > 0 {
		from := queue[0]
		queue = queue[1:]
		w := g.states[from]
		seen := map[int32]bool{}
		for _, obs := range observations(w) {
			next, eff, reason := Step(w.rec, obs, cfg)
			checkRecord(t, w, obs, next, eff, reason)
			for _, jump := range []time.Duration{time.Minute, time.Hour} {
				landings := []bool{false}
				if eff.Kind == FastForward && w.main == eff.Base {
					landings = append(landings, true)
				}
				for _, lands := range landings {
					n := w
					n.rec, n.now = next, w.now.Add(jump)
					if lands {
						n.main = eff.Head
						for _, m := range next.Members {
							if n.published[m.ID-1] == m.Head {
								t.Fatalf("PR %d published a second time at head %s\nfrom %s\neffect %+v", m.ID, m.Head, w.key(), eff)
							}
							n.merged[m.ID-1], n.published[m.ID-1] = true, m.Head
						}
					}
					for _, e := range externals(n) {
						to, isNew := g.id(e)
						if to == from && w.rec.Phase == Idle && reason == "idle" {
							continue // the quiescent idle state
						}
						if isNew {
							queue = append(queue, to)
						}
						if !seen[to] {
							seen[to] = true
							g.edges[from] = append(g.edges[from], to)
						}
					}
				}
			}
		}
	}
	return g
}

func checkRecord(t *testing.T, w world, obs Observation, next Record, eff Effect, reason string) {
	t.Helper()
	fail := func(msg string) {
		t.Fatalf("%s\nfrom %s\nobs runs=%q replay=%q verdict=%+v build=%+v\nnext %+v\neffect %+v (%s)",
			msg, w.key(), obs.Runs, obs.Replay, obs.Verdict, obs.Build, next, eff, reason)
	}
	if next.Phase != Idle {
		if len(next.Members) == 0 || next.Key == "" || next.Deadline.Before(obs.Now) {
			fail("non-idle record without members, key, or with a passed deadline")
		}
	}
	if (next.Phase == Testing || next.Phase == Replaying || next.Phase == Publishing) && next.Head == "" {
		fail("batch phase without a head")
	}
	if next.Phase == Publishing && w.rec.Phase != Publishing {
		passed := w.rec.Phase == Testing && obs.Runs == RunPassed
		merge := w.rec.Phase == Replaying && obs.Verdict != nil && obs.Verdict.Kind == VerdictMerge
		if !passed && !merge {
			fail("publishing without a pass or a merge verdict")
		}
	}
	if eff.Kind != None && !slices.Contains(Effects, eff.Kind) {
		fail("effect outside machine.Effects")
	}
	if eff.Kind == StartReplay && (len(eff.Commits) != len(next.Members)+1 || eff.Commits[0] != next.Base || eff.Commits[len(eff.Commits)-1] != next.Head) {
		fail("replay without main and one commit per member")
	}
	if eff.Kind == FastForward {
		if next.Phase != Publishing || eff.Head != next.Head || eff.Base != next.Base || eff.Base != w.rec.Base {
			fail("fast-forward outside a publishing batch")
		}
	}
	for id, ex := range next.Excluded {
		if !slices.ContainsFunc(obs.Changes, func(c Change) bool { return c.ID == id && c.Head == ex.Head }) {
			fail(fmt.Sprintf("exclusion of %d for a head that is not labelled", id))
		}
	}
}

// longest returns the longest path in the graph, failing on any cycle.
func longest(t *testing.T, g *graph) int {
	const (
		white = iota
		grey
		black
	)
	color, depth := make([]int8, len(g.states)), make([]int, len(g.states))
	var visit func(k int32, path []int32) int
	visit = func(k int32, path []int32) int {
		switch color[k] {
		case grey:
			i := slices.Index(path, k)
			var lines []string
			for _, p := range path[i:] {
				lines = append(lines, g.keys[p])
			}
			t.Fatalf("cycle of %d ticks:\n%s", len(path)-i, strings.Join(lines, "\n"))
		case black:
			return depth[k]
		}
		color[k] = grey
		best := 0
		for _, to := range g.edges[k] {
			best = max(best, 1+visit(to, append(path, k)))
		}
		color[k], depth[k] = black, best
		return best
	}
	most := 0
	for k := range g.states {
		most = max(most, visit(int32(k), nil))
	}
	return most
}

func TestEveryPathEndsIdle(t *testing.T) {
	start := world{now: t0, main: "m", rec: Record{Phase: Idle},
		heads: [prs]string{"a", "b", "c"}, labelled: [prs]bool{true, true, true},
		labelledAt: [prs]time.Time{t0.Add(-3 * time.Minute), t0.Add(-2 * time.Minute), t0.Add(-time.Minute)},
		pushes:     1, unlabels: 1, relabels: 1, mainMoves: 1}
	g := explore(t, start)
	most := longest(t, g)

	quiet := 0
	for k, w := range g.states {
		if w.pushes+w.unlabels+w.relabels+w.mainMoves > 0 {
			continue
		}
		if len(g.edges[k]) == 0 {
			if w.rec.Phase != Idle || len(candidates(w.rec, Observation{Changes: w.changes()}, cfg)) != 0 {
				t.Fatalf("stuck in %s", g.keys[k])
			}
			quiet++
		}
	}
	t.Logf("%d states, %d end states with nothing left to batch, longest path %d ticks", len(g.states), quiet, most)
}
