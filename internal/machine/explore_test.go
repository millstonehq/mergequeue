package machine

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The explorer builds every state the queue can reach with three labeled PRs, a batch of
// at most two, and an adversary that picks every observation each tick: builds that never
// land or conflict, runs that never start or never finish, replays that crash or return
// any verdict (including a culprit outside the batch), fast-forwards that are refused,
// authors and humans who push, unlabel, relabel or move main mid-batch, a reporter that
// removes the label of an excluded PR or fails to, a push that lands between the queue's
// read and an API merge, a label time that reads as unknown for one tick, and bots that commit
// to main at ignored paths, after which the batch is rebuilt on main and that rebuild is
// accepted, rejected, malformed, stale or never returned. Reads can fail in every phase.
// Time advances one minute per tick or jumps past every deadline.
//
// It checks, on every transition:
//   - main only moves to a batch head, by fast-forward from the batch's base, after the
//     required runs passed or the replay found no culprit, or to the recorded rebuild of
//     that batch, from the main it was rebuilt on;
//   - a rebuild is recorded only in Publishing, and the tested base, head, commits and key
//     are never rewritten while the batch lives;
//   - a rebuild is requested only when main moved off the base being published from;
//   - no PR is published twice at the same head, even when main moves on top of a
//     fast-forward before the queue sees it land;
//   - every non-idle record has members, a key and a deadline in the future;
//   - a PR pushed after the queue recorded its label is excluded once a read shows the
//     push, and is never put in a new batch;
// and on the whole graph:
//   - it has no cycle, so every path ends; idle ticks with no work or a failed read
//     that leave the world unchanged are omitted;
//   - every state with no external event left reaches that idle state.

// Two-minute limits keep the graph small: a phase can be observed at 2, 1 and 0 minutes
// left and past its deadline, which covers waiting, the last tick and expiry.
var cfg = Config{MaxBatch: 2, StartLimit: time.Minute, BatchTimeout: 2 * time.Minute,
	ReplayLimit: 2 * time.Minute, PublishLimit: 2 * time.Minute}

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const prs = 3

type world struct {
	states    *[prs]CheckState
	rec       Record
	now       time.Time
	main      string
	heads     [prs]string
	labeled   [prs]bool
	labeledAt [prs]time.Time
	merged    [prs]bool   // squash mode keeps merged PRs open and labeled: the worst case
	published [prs]string // the head each PR was last published at
	pushed    [prs]bool   // pushed after the queue recorded its current label
	pushLimit int         // per PR limit on pushes; zero uses only the shared budget
	pushes    int         // external events left of each kind
	unlabels  int
	relabels  int
	mainMoves int
	pins      int  // commits to main at ignored paths left
	mergeMode bool // GitHub takes a landed PR out of the open queue
	api       bool
	refusals  int
	refused   Member // the API walk permits one permanent refusal
	// reportFails is how many times the reporter may fail to remove an excluded PR's label.
	reportFails  int
	reporterDown bool // the reporter never removes a label
	// labelUnknown makes a PR's label time read as unknown on the next tick.
	labelUnknown   [prs]bool
	labelReadFails int
}

func (w world) changes() []Change {
	var out []Change
	for i := range prs {
		if w.labeled[i] {
			at := w.labeledAt[i]
			if w.labelUnknown[i] {
				at = time.Time{}
			}
			r := Readiness{State: Ready}
			if w.states != nil {
				r.State = w.states[i]
				if r.State == Red {
					r.Reason = "required check lint concluded FAILURE"
				}
			}
			out = append(out, Change{ID: i + 1, Head: w.heads[i], LabeledAt: at, Readiness: r})
		}
	}
	return out
}

// key is the state identity: everything Step can tell apart, with times reduced to what
// Step compares.
func (w *world) key() string {
	// This runs for every edge, including duplicate successors. Avoid
	// formatting whole structs and arrays through reflection.
	var b strings.Builder
	b.Grow(192)
	field := func(s string) {
		b.WriteString(s)
		b.WriteByte('|')
	}
	number := func(n int) { field(strconv.Itoa(n)) }
	member := func(m Member) {
		number(m.ID)
		field(m.Head)
	}
	r := &w.rec
	field(string(r.Phase))
	field(r.Base)
	number(len(r.Members))
	for _, m := range r.Members {
		member(m)
	}
	field(r.Head)
	if r.Phase != Idle {
		number(max(-1, int(r.Deadline.Sub(w.now)/time.Minute)))
	}
	field(w.main)
	if c := r.Candidate; c != nil {
		field("candidate")
		field(c.Base)
		field(c.Head)
	}
	for i := range prs {
		field(w.heads[i])
		field(strconv.FormatBool(w.labeled[i]))
		field(strconv.FormatBool(w.merged[i]))
		field(w.published[i])
		if ex, ok := r.Excluded[i+1]; ok {
			field("excluded")
			field(ex.Head)
			field(ex.Reason)
			field(strconv.FormatBool(w.labeledAt[i].After(ex.Since())))
		}
		if a, ok := r.Admitted[i+1]; ok {
			field("admitted")
			field(a.Head)
			field(strconv.FormatBool(a.LabeledAt.Equal(w.labeledAt[i])))
		}
		field(strconv.FormatBool(w.pushed[i]))
		field(strconv.FormatBool(w.labelUnknown[i]))
	}
	number(w.pushes)
	number(w.unlabels)
	number(w.relabels)
	number(w.mainMoves)
	number(w.pins)
	number(w.reportFails)
	number(w.labelReadFails)
	if w.api {
		number(w.refusals)
		member(w.refused)
	}
	return b.String()
}

// observations lists every observation the adversary may present in w's phase.
func observations(w world) []Observation {
	_, head := target(w.rec)
	base := Observation{Now: w.now, Main: w.main, Changes: w.changes(),
		Landed: w.rec.Phase == Publishing && strings.HasPrefix(w.main, head+"+")}
	// main's change since the tested base is ignorable when it is only commits at ignored paths.
	if rest, ok := strings.CutPrefix(w.main, w.rec.Base); w.rec.Base != "" && ok && rest != "" {
		base.MainIgnorable = strings.ReplaceAll(rest, "+pin", "") == ""
	}
	out := []Observation{{Now: w.now, ReadFailed: true}}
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
			if !w.mergeMode {
				o = base
				o.Build = &Build{AlreadyMerged: id}
				out = append(out, o)
			}
		}
	case Testing:
		for _, r := range []RunState{RunUnknown, RunNone, RunRunning, RunPassed, RunFailed} {
			o := base
			o.Runs = r
			out = append(out, o)
			if r == RunFailed {
				o.NoFailedJobs = true
				out = append(out, o)
			}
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
	case Publishing:
		out = append(out, base)
		if w.api {
			if w.now.After(w.rec.Deadline) && !slices.ContainsFunc(w.rec.Members, func(m Member) bool {
				return w.published[m.ID-1] != m.Head
			}) {
				o := base
				result := apiFinished(w, w.rec.Base)
				o.Landing = &result
				out = append(out, o)
			}
			break
		}
		rebuilt := "c" + BatchKey(w.main, w.rec.Members, time.Time{})[:6]
		var commits []string
		for i := range w.rec.Members {
			commits = append(commits, fmt.Sprintf("%s.%d", rebuilt, i))
		}
		commits[len(commits)-1] = rebuilt
		for _, c := range []CandidateResult{
			{Base: w.main, Head: rebuilt, Commits: commits},
			{Base: w.main, Rejected: "differs from the tested tree"},
			{Base: w.main, Head: rebuilt},                         // no member commits
			{Base: w.main + "~", Head: rebuilt, Commits: commits}, // built on an older main
		} {
			o := base
			o.Candidate = &c
			out = append(out, o)
		}
		if b, _ := target(w.rec); w.rec.Candidate != nil && w.main == b {
			o := base // a stale read of main: the tested base, behind the rebuild's base
			o.Main, o.MainBehind, o.MainIgnorable, o.Landed = w.rec.Base, true, false, false
			out = append(out, o)
		}
	default:
		out = append(out, base)
	}
	return out
}

// admitted reports whether the queue has recorded PR i's current label. A push before that
// is taken as the labeled head: the queue cannot tell it from one made before the label.
func admitted(w world, i int) bool {
	a, ok := w.rec.Admitted[i+1]
	return ok && a.LabeledAt.Equal(w.labeledAt[i])
}

// reported models the reporter after a tick with a successful read: it removes the label of
// every labeled PR with an exclusion other than merged, unless it fails.
func reported(variants []world) []world {
	var out []world
	for _, w := range variants {
		if w.reporterDown {
			out = append(out, w)
			continue
		}
		removed := w
		for i := range prs {
			if ex, ok := w.rec.Excluded[i+1]; ok && w.labeled[i] && ex.Reason != "merged" {
				removed.labeled[i] = false
			}
		}
		out = append(out, removed)
		if removed.labeled != w.labeled && w.reportFails > 0 {
			w.reportFails--
			out = append(out, w)
		}
	}
	return out
}

// externals lists every event outside the queue that may happen before the next tick.
func externals(out []world, w world) []world {
	out = append(out[:0], w)
	for i := range prs {
		if w.pushes > 0 && w.labeled[i] {
			n := w
			n.pushes--
			if w.pushLimit == 0 || strings.Count(n.heads[i], "'") < w.pushLimit {
				n.heads[i] += "'"
				n.pushed[i] = n.pushed[i] || admitted(w, i)
				out = append(out, n)
			}
		}
		if w.labelReadFails > 0 && w.labeled[i] {
			n := w
			n.labelReadFails--
			n.labelUnknown[i] = true
			out = append(out, n)
		}
		if w.unlabels > 0 && w.labeled[i] {
			n := w
			n.unlabels--
			n.labeled[i] = false
			out = append(out, n)
		}
		if w.relabels > 0 && !w.merged[i] {
			n := w
			n.relabels--
			n.labeled[i], n.labeledAt[i], n.pushed[i] = true, w.now, false
			out = append(out, n)
		}
	}
	if w.mainMoves > 0 {
		n := w
		n.mainMoves--
		n.main += "+human"
		out = append(out, n)
	}
	if w.pins > 0 {
		n := w
		n.pins--
		n.main += "+pin"
		out = append(out, n)
	}
	return out
}

type graph struct {
	ids         map[string]int32
	states      []*world
	keys        []string
	edges       [][]int32
	apiOutcomes map[string]int
	relabels    map[string]int // exclusion events involving a relabel
}

func (g *graph) id(w *world) (int32, bool) {
	k := w.key()
	if id, ok := g.ids[k]; ok {
		return id, false
	}
	id := int32(len(g.states))
	copyOfWorld := *w
	g.ids[k] = id
	g.states, g.keys, g.edges = append(g.states, &copyOfWorld), append(g.keys, k), append(g.edges, nil)
	return id, true
}

func explore(t *testing.T, start world, config Config) *graph {
	g := &graph{ids: map[string]int32{}, apiOutcomes: map[string]int{}, relabels: map[string]int{}}
	first, _ := g.id(&start)
	queue := []int32{first}
	var events []world
	for len(queue) > 0 {
		from := queue[0]
		queue = queue[1:]
		w := *g.states[from]
		seen := map[int32]bool{}
		for _, obs := range observations(w) {
			next, eff, reason := Step(w.rec, obs, config)
			checkRecord(t, w, obs, next, eff, reason)
			checkRelabels(t, w, obs, next, config, g.relabels)
			for _, jump := range []time.Duration{time.Minute, time.Hour} {
				landings := []bool{false}
				if eff.Kind == FastForward && w.main == eff.Base {
					landings = append(landings, true)
				}
				for _, lands := range landings {
					n := w
					n.rec, n.now = next, w.now.Add(jump)
					n.labelUnknown = [prs]bool{}
					if lands {
						n.main = eff.Head
						for _, m := range next.Members {
							if n.published[m.ID-1] == m.Head {
								t.Fatalf("PR %d published a second time at head %s\nfrom %s\neffect %+v", m.ID, m.Head, w.key(), eff)
							}
							n.merged[m.ID-1], n.published[m.ID-1] = true, m.Head
							if n.mergeMode && n.heads[m.ID-1] == m.Head {
								n.labeled[m.ID-1] = false
							}
						}
					}
					variants := []world{n}
					if eff.Kind == LandMembers {
						variants = apiOutcomes(t, n, obs, eff, config, g.apiOutcomes)
					}
					if !obs.ReadFailed {
						variants = reported(variants)
					}
					for _, variant := range variants {
						events = externals(events, variant)
						for i := range events {
							to, isNew := g.id(&events[i])
							if to == from && w.rec.Phase == Idle && (reason == "idle" || obs.ReadFailed) {
								continue // idle with no work or no observation cannot advance time toward a deadline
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
		// Cycle detection needs only keys and edges. Only terminal worlds
		// are inspected again after breadth-first expansion.
		if len(g.edges[from]) > 0 {
			g.states[from] = nil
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
	if w.states != nil && w.rec.Phase == Idle && !obs.ReadFailed {
		for _, c := range Candidates(w.rec, obs) {
			_, out := next.Excluded[c.ID]
			if out != (c.Readiness.State == Red) {
				fail("only a red candidate may be excluded")
			}
		}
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
	if w.refused.ID != 0 && slices.Contains(next.Members, w.refused) {
		fail("refused member batched again at the same head")
	}
	if eff.Kind != None && !slices.Contains(Effects, eff.Kind) {
		fail("effect outside machine.Effects")
	}
	if eff.Kind == StartReplay && (len(eff.Commits) != len(next.Members)+1 || eff.Commits[0] != next.Base || eff.Commits[len(eff.Commits)-1] != next.Head) {
		fail("replay without main and one commit per member")
	}
	if eff.Kind == LandMembers {
		if !w.api || next.Phase != Publishing || eff.Head != w.rec.Head || !slices.Equal(eff.Members, w.rec.Members) {
			fail("API landing without the tested batch and order")
		}
	} else if eff.Kind == FastForward {
		if w.api {
			fail("ref update during API landing")
		}
		if b, h := target(next); next.Phase != Publishing || eff.Base != b || eff.Head != h {
			fail("fast-forward to something other than the batch or its recorded rebuild")
		}
		if next.Candidate == nil && (eff.Base != w.rec.Base || eff.Head != w.rec.Head) {
			fail("fast-forward that is not the tested batch")
		}
		if next.Candidate != nil && eff.Base != obs.Main {
			fail("fast-forward of a rebuild from a main other than the one it was built on")
		}
	}
	if next.Candidate != nil && next.Phase != Publishing {
		fail("rebuild recorded outside Publishing")
	}
	if next.Candidate != nil && w.rec.Phase != Publishing {
		fail("rebuild recorded on entering Publishing, before main was compared")
	}
	if w.rec.Phase != Idle && next.Phase != Idle && !slices.Equal(next.Members, w.rec.Members) {
		fail("batch member heads rewritten")
	}
	if w.rec.Phase != Idle && w.rec.Phase != Building && next.Phase != Idle {
		if next.Base != w.rec.Base || next.Head != w.rec.Head || next.Key != w.rec.Key || !slices.Equal(next.Commits, w.rec.Commits) {
			fail("tested base, head, commits or key rewritten")
		}
	}
	if eff.Kind == DoCandidate {
		if b, _ := target(next); next.Phase != Publishing || obs.Main == b || !obs.MainIgnorable || eff.Base != obs.Main || eff.Key != next.Key {
			fail("rebuild requested while main is the base being published from, or moved outside ignored paths")
		}
	}
	if obs.ReadFailed {
		if eff.Kind != None {
			fail("effect after a failed read")
		}
		if w.rec.Phase == Idle || !obs.Now.After(w.rec.Deadline) {
			if !reflect.DeepEqual(w.rec, next) {
				fail("record changed without a deadline")
			}
			return
		}
		if next.Phase != Idle {
			fail("failed read blocked deadline")
		}
		want := len(w.rec.Excluded)
		for _, m := range w.rec.Members {
			if _, before := w.rec.Excluded[m.ID]; before {
				continue
			}
			want++
			if next.Excluded[m.ID].Head != m.Head {
				fail("deadline did not exclude recorded head")
			}
		}
		for id, ex := range w.rec.Excluded {
			if next.Excluded[id] != ex {
				fail("failed read changed prior exclusion")
			}
		}
		if len(next.Excluded) != want {
			fail("unexpected deadline exclusions")
		}
		return
	}
	for id, ex := range next.Excluded {
		if !slices.ContainsFunc(obs.Changes, func(c Change) bool { return c.ID == id && c.Head == ex.Head }) {
			fail(fmt.Sprintf("exclusion of %d for a head that is not labeled", id))
		}
	}
	// A PR pushed since its label was added is out of the queue once a read shows the push.
	for _, c := range obs.Changes {
		if _, out := next.Excluded[c.ID]; w.pushed[c.ID-1] && c.Head == w.heads[c.ID-1] && !out {
			fail(fmt.Sprintf("PR %d pushed after its label is not excluded", c.ID))
		}
	}
	if w.rec.Phase == Idle && next.Phase == Building {
		for _, m := range next.Members {
			if w.pushed[m.ID-1] {
				fail(fmt.Sprintf("PR %d batched after a push without a new label", m.ID))
			}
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
	for _, c := range []struct {
		name   string
		budget world // external events left of each kind
		want   int   // states; 0 skips the count
	}{
		{"no ignored paths", world{pushes: 1, unlabels: 1, relabels: 1, mainMoves: 1}, 137274},
		{"no ignored paths with every label removal failing", world{pushes: 1, unlabels: 1, relabels: 1, mainMoves: 1, reporterDown: true}, 0},
		// Unlabeling and relabeling only lift exclusions, and a rejected rebuild excludes
		// nothing. Without them this walk takes seconds; with relabel it takes minutes.
		{"one commit at ignored paths", world{pushes: 1, mainMoves: 1, pins: 1}, 0},
		{"one commit at ignored paths in merge mode", world{pushes: 1, mainMoves: 1, pins: 1, mergeMode: true}, 0},
		// A pushed member leaves the queue; a relabel brings it back at its new head.
		{"one push per PR and a relabel", world{pushes: prs, pushLimit: 1, relabels: 1}, 0},
		{"two pushes from the same PR and a relabel", world{pushes: 2, relabels: 1}, 0},
		{"two pushes and a failed label removal", world{pushes: 2, reportFails: 1}, 0},
		{"a push around an unknown label time", world{pushes: 2, labelReadFails: 2, relabels: 1}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			everyPathEndsIdle(t, c.budget, c.want, cfg)
		})
	}
}

func everyPathEndsIdle(t *testing.T, budget world, want int, config Config) {
	start := world{states: budget.states, now: t0, main: "m", rec: Record{Phase: Idle},
		heads: [prs]string{"a", "b", "c"}, labeled: [prs]bool{true, true, true},
		labeledAt: [prs]time.Time{t0.Add(-3 * time.Minute), t0.Add(-2 * time.Minute), t0.Add(-time.Minute)},
		pushLimit: budget.pushLimit, pushes: budget.pushes, unlabels: budget.unlabels, relabels: budget.relabels, mainMoves: budget.mainMoves, pins: budget.pins, mergeMode: budget.mergeMode, api: config.LandViaAPI, refusals: budget.refusals,
		reportFails: budget.reportFails, reporterDown: budget.reporterDown, labelReadFails: budget.labelReadFails}
	g := explore(t, start, config)
	if want != 0 && len(g.states) != want {
		t.Errorf("%d states, want %d", len(g.states), want)
	}
	if config.LandViaAPI {
		for _, event := range []string{"crash after a prefix", "refusal after a prefix", "ignored move between merges", "other move between merges", "push before a merge"} {
			if g.apiOutcomes[event] == 0 {
				t.Errorf("API explorer did not exercise %s", event)
			}
			t.Logf("%s: %d transitions", event, g.apiOutcomes[event])
		}
	}
	most := longest(t, g)

	quiet := 0
	for k, w := range g.states {
		if len(g.edges[k]) != 0 {
			continue
		}
		if w.pushes+w.unlabels+w.relabels+w.mainMoves+w.pins+w.reportFails+w.labelReadFails > 0 {
			continue
		}
		if w.rec.Phase != Idle || slices.ContainsFunc(Candidates(w.rec, Observation{Changes: w.changes()}), func(c Change) bool { return c.Readiness.State == Ready || c.Readiness.State == Red }) {
			t.Fatalf("stuck in %s", g.keys[k])
		}
		quiet++
	}
	t.Logf("%d states, %d end states with nothing left to batch, longest path %d ticks", len(g.states), quiet, most)
}

// checkRelabels holds an exclusion to the label time read when it was written: a relabel
// after it lifts it, a relabel before it (such as one made while the PR was a batch member)
// does not.
func checkRelabels(t *testing.T, w world, obs Observation, next Record, config Config, coverage map[string]int) {
	t.Helper()
	if obs.ReadFailed {
		return
	}
	for _, c := range obs.Changes {
		old, was := w.rec.Excluded[c.ID]
		ex, is := next.Excluded[c.ID]
		relabeled := was && old.Head == c.Head && c.LabeledAt.After(old.Since())
		switch {
		case relabeled && is && ex == old:
			t.Fatalf("PR %d relabeled at %s after its exclusion %+v stayed excluded\nfrom %s", c.ID, c.LabeledAt, old, w.key())
		case relabeled:
			coverage["relabel after exclusion"]++
		case was && !is && old.Head == c.Head:
			t.Fatalf("PR %d lifted from exclusion %+v at label time %s, not a relabel after it\nfrom %s", c.ID, old, c.LabeledAt, w.key())
		}
		// Testing started at its deadline less the batch timeout; a label time after that is a
		// relabel while the PR was a member.
		if !was && is && w.rec.Phase == Testing && isMember(w.rec, c.ID) && c.LabeledAt.After(w.rec.Deadline.Add(-config.BatchTimeout)) {
			if !ex.LabeledAt.Equal(c.LabeledAt) {
				t.Fatalf("PR %d excluded during Testing with label time %s, read %s", c.ID, ex.LabeledAt, c.LabeledAt)
			}
			coverage["relabel during Testing then exclusion"]++
		}
	}
}

// apiOutcomes models the forge becoming the source of truth after each merge.
// Returning a prefix without a result models a crash or transient failure.
func apiOutcomes(t *testing.T, w world, obs Observation, effect Effect, config Config, coverage map[string]int) []world {
	t.Helper()
	var outcomes []world
	finish := func(n world, result LandingResult) world {
		obs.Landing = &result
		next, after, why := Step(n.rec, obs, config)
		checkRecord(t, n, obs, next, after, why)
		if next.Phase != Idle || after.Kind != None || why != result.Reason {
			t.Fatalf("terminal API result did not end the batch: %+v, %q", next, why)
		}
		n.rec = next
		return n
	}
	for i, member := range effect.Members {
		if w.merged[member.ID-1] {
			continue
		}
		outcomes = append(outcomes, w)
		if i > 0 {
			coverage["crash after a prefix"]++
		}
		if w.refusals > 0 {
			if i > 0 {
				coverage["refusal after a prefix"]++
			}
			n := w
			n.refusals--
			n.refused = member
			outcomes = append(outcomes, finish(n, LandingResult{RefusedID: member.ID, Reason: "forge refused"}))
		}
		if !w.labeled[member.ID-1] || w.heads[member.ID-1] != member.Head {
			return append(outcomes, finish(w, LandingResult{RefusedID: member.ID, Reason: "member changed"}))
		}
		if w.pushes > 0 {
			// The author pushes after the tick read the queue; the forge refuses the stale head.
			coverage["push before a merge"]++
			n := w
			n.pushes--
			n.heads[member.ID-1] += "'"
			n.pushed[member.ID-1] = n.pushed[member.ID-1] || admitted(w, member.ID-1)
			outcomes = append(outcomes, finish(n, LandingResult{RefusedID: member.ID, Reason: "head branch was modified"}))
		}
		for _, earlier := range effect.Members[:i] {
			if w.published[earlier.ID-1] != earlier.Head {
				t.Fatalf("merging #%d before #%d", member.ID, earlier.ID)
			}
		}
		if i > 0 {
			earlier := fmt.Sprintf("+merge%d", effect.Members[i-1].ID)
			_, after, _ := strings.Cut(strings.TrimPrefix(w.main, effect.Base), earlier)
			if strings.Contains(after, "+pin") {
				coverage["ignored move between merges"]++
			}
			if strings.Contains(after, "+human") {
				coverage["other move between merges"]++
			}
		}
		w.merged[member.ID-1], w.labeled[member.ID-1] = true, false
		w.published[member.ID-1] = member.Head
		w.main += fmt.Sprintf("+merge%d", member.ID)
	}
	return append(outcomes, w, finish(w, apiFinished(w, effect.Base)))
}

func apiFinished(w world, base string) LandingResult {
	reason := "merged"
	if strings.Contains(strings.TrimPrefix(w.main, base), "+human") {
		reason = "merged; main differs from the tested tree"
	}
	return LandingResult{Reason: reason}
}

func TestEveryPathEndsIdleAPI(t *testing.T) {
	config := cfg
	config.LandViaAPI = true
	everyPathEndsIdle(t, world{pushes: 1, refusals: 1, pins: 1, mainMoves: 1, mergeMode: true}, 0, config)
}

func TestReadinessPathsEndIdle(t *testing.T) {
	for n := range 64 {
		states := [prs]CheckState{CheckState(n % 4), CheckState((n / 4) % 4), CheckState(n / 16)}
		everyPathEndsIdle(t, world{states: &states, pushes: 1, relabels: 1}, 0, cfg)
	}
}

func TestRelabelWithFastRunnerClock(t *testing.T) {
	obs := Observation{Now: t0.Add(time.Hour), Main: "m", Changes: []Change{{ID: 1, Head: "a", LabeledAt: t0, Readiness: Readiness{State: Red, Reason: "failed"}}}}
	rec, _, _ := Step(Record{Phase: Idle}, obs, cfg)
	if rec.Excluded[1].Reason != "failed" {
		t.Fatal(rec)
	}
	obs.Changes[0].Readiness = Readiness{State: Ready}
	if len(Candidates(rec, obs)) != 0 {
		t.Fatal("unchanged label readmitted")
	}
	obs.Changes[0].LabeledAt = t0.Add(time.Second)
	next, _, _ := Step(rec, obs, cfg)
	if len(next.Excluded) != 0 || len(next.Members) != 1 || next.Members[0].ID != 1 {
		t.Fatal(next)
	}
}

// A relabel while a PR is a batch member is read before the batch excludes it, so it must not
// lift that exclusion; a relabel after the exclusion must. checkRelabels asserts both on every
// transition; this walk asserts it reached each case.
func TestRelabelAroundExclusion(t *testing.T) {
	start := world{now: t0, main: "m", rec: Record{Phase: Idle},
		heads: [prs]string{"a", "b", "c"}, labeled: [prs]bool{true, true, true},
		labeledAt: [prs]time.Time{t0.Add(-3 * time.Minute), t0.Add(-2 * time.Minute), t0.Add(-time.Minute)},
		relabels:  2, labelReadFails: 1}
	g := explore(t, start, cfg)
	for _, event := range []string{"relabel during Testing then exclusion", "relabel after exclusion"} {
		if g.relabels[event] == 0 {
			t.Errorf("explorer did not reach %s", event)
		}
		t.Logf("%s: %d transitions", event, g.relabels[event])
	}
}

// A record written before exclusions carried a label time compares a relabel with the
// exclusion's own time. Loaded by this version, every path still ends idle, the merged PR is
// never published again, and a relabel after the exclusion admits the excluded PR again.
func TestRecordWithoutExclusionLabelTimes(t *testing.T) {
	old := `{"Version":1,"Phase":"idle",
		"Excluded":{
			"1":{"head":"a","at":"2026-01-01T00:00:00Z","reason":"broke [TestX]"},
			"2":{"head":"b","at":"2026-01-01T00:00:00Z","reason":"merged"}},
		"Admitted":{
			"1":{"head":"a","labeled_at":"2025-12-31T23:57:00Z"},
			"2":{"head":"b","labeled_at":"2025-12-31T23:58:00Z"},
			"3":{"head":"c","labeled_at":"2025-12-31T23:59:00Z"}}}`
	var rec Record
	if err := json.Unmarshal([]byte(old), &rec); err != nil {
		t.Fatal(err)
	}
	for id, ex := range rec.Excluded {
		if !ex.LabeledAt.IsZero() || !ex.Since().Equal(t0) {
			t.Fatalf("exclusion %d loaded as %+v", id, ex)
		}
	}
	start := world{now: t0.Add(time.Minute), main: "m+b", rec: rec,
		heads: [prs]string{"a", "b", "c"}, labeled: [prs]bool{true, true, true},
		labeledAt: [prs]time.Time{t0.Add(-3 * time.Minute), t0.Add(-2 * time.Minute), t0.Add(-time.Minute)},
		merged:    [prs]bool{false, true, false}, published: [prs]string{"", "b", ""},
		pushes: 1, relabels: 1}
	g := explore(t, start, cfg)
	if g.relabels["relabel after exclusion"] == 0 {
		t.Error("explorer did not lift an exclusion from the old record by a relabel")
	}
	quiet := 0
	for k, w := range g.states {
		if len(g.edges[k]) == 0 {
			if w.rec.Phase != Idle {
				t.Fatalf("stuck in %s", g.keys[k])
			}
			quiet++
		}
	}
	t.Logf("%d states, %d end states", len(g.states), quiet)
}
