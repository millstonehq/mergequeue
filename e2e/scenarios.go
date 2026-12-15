package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// scenario drives the sandbox through one case and returns nil only when its pass condition
// held before the context's deadline.
type scenario struct {
	name string
	run  func(ctx context.Context, s *scenarioRun) error
}

var scenarios = []scenario{
	{name: "merged", run: scenarioMerged},
	{name: "culprit", run: scenarioCulprit},
	{name: "undecided", run: scenarioUndecided},
	{name: "red-main", run: scenarioRedMain},
	{name: "main-moves", run: scenarioMainMoves},
	{name: "ignored-move", run: scenarioIgnoredMove},
}

// Text the queue writes that the scenarios look for.
const (
	commentMarker  = "<!-- mq "
	mergedComment  = "Merged by the merge queue"
	removedComment = "Removed from the merge queue"
	noCulprit      = "the replay did not identify a culprit"
	mainMovedLog   = "idle: main moved"
	rebuiltLog     = "rebuilt on main"
	// ignoredDir holds the sandbox's [ignore] paths.
	ignoredDir = "pins/"
)

type scenarioRun struct {
	r      *repo
	method string
	name   string
	poll   time.Duration
	prs    []pull // every pull request the scenario opened, for diagnostics
}

func (s *scenarioRun) path(letter string) string {
	return "cases/" + s.name + "-" + letter + ".txt"
}

// harmless adds a file no test reads.
func (s *scenarioRun) harmless(letter string) change {
	content := fmt.Sprintf("harmless change %s %s\n", s.name, letter)
	return change{s.path(letter): &content}
}

// containing adds a file holding word, which a test counts.
func (s *scenarioRun) containing(letter, word string) change {
	content := word + "\n"
	return change{s.path(letter): &content}
}

func (s *scenarioRun) open(ctx context.Context, letter string, c change) (pull, error) {
	p, err := s.r.openPR(ctx, "e2e/"+s.name+"-"+letter, s.name+" "+letter, c)
	if err == nil {
		s.prs = append(s.prs, p)
	}
	return p, err
}

// until polls check until it holds, and fails with its last detail at the deadline.
func (s *scenarioRun) until(ctx context.Context, what string, check func(context.Context) (bool, string, error)) error {
	s.r.logf("waiting: %s", what)
	detail := "not checked"
	for {
		ok, d, err := check(ctx)
		switch {
		case err != nil && permanent(err):
			return fmt.Errorf("%s: %w", what, err)
		case err != nil && ctx.Err() == nil:
			detail = "error: " + err.Error()
		case ok:
			s.r.logf("reached: %s", what)
			return nil
		case d != "":
			detail = d
		}
		if err := sleep(ctx, s.poll); err != nil {
			return fmt.Errorf("%s: not reached before the deadline; last: %s", what, detail)
		}
	}
}

// enqueue waits for each change's own check, then for every tick to finish, labels the
// changes in order and dispatches one tick, so a single tick sees all of them.
func (s *scenarioRun) enqueue(ctx context.Context, prs ...pull) error {
	for _, p := range prs {
		err := s.until(ctx, fmt.Sprintf("%q passed on #%d", prCheck, p.Number), func(ctx context.Context) (bool, string, error) {
			ok, err := s.r.checkPassed(ctx, p.Head)
			return ok, "check not finished", err
		})
		if err != nil {
			return err
		}
	}
	// A finished check starts a tick through workflow_run a few seconds later, so the tick
	// workflow has to be idle on two polls in a row.
	quiet := 0
	err := s.until(ctx, "no tick in flight", func(ctx context.Context) (bool, string, error) {
		idle, err := s.r.ticksIdle(ctx)
		if err != nil || !idle {
			quiet = 0
			return false, "a tick is queued or running", err
		}
		quiet++
		return quiet >= 2, "", nil
	})
	if err != nil {
		return err
	}
	for _, p := range prs {
		if err := s.r.addLabel(ctx, p.Number); err != nil {
			return err
		}
	}
	return s.r.dispatchTick(ctx)
}

func (s *scenarioRun) onMain(ctx context.Context, path string) (bool, error) {
	return s.r.exists(ctx, sandboxBase, path)
}

// landed reports whether GitHub shows p as merged the way the method merges it: with merge,
// GitHub marks it merged once main contains its head; with squash, the queue closes it with a
// comment linking the batch.
func (s *scenarioRun) landed(ctx context.Context, p pull) (bool, string, error) {
	pr, err := s.r.pr(ctx, p.Number)
	if err != nil {
		return false, "", err
	}
	detail := fmt.Sprintf("#%d state %s, merged %v", p.Number, pr.GetState(), pr.GetMerged())
	if s.method == "merge" {
		return pr.GetMerged(), detail, nil
	}
	if pr.GetState() != "closed" || pr.GetMerged() {
		return false, detail, nil
	}
	comments, err := s.r.comments(ctx, p.Number)
	if err != nil {
		return false, detail, err
	}
	ok := slices.ContainsFunc(comments, func(c string) bool {
		return strings.Contains(c, commentMarker) && strings.Contains(c, mergedComment)
	})
	return ok, detail + ", no merge comment yet", nil
}

// removed reports whether the queue removed p with a comment naming reason and took the
// label off.
func (s *scenarioRun) removed(ctx context.Context, p pull, reason string) (bool, string, error) {
	comments, err := s.r.comments(ctx, p.Number)
	if err != nil {
		return false, "", err
	}
	commented := slices.ContainsFunc(comments, func(c string) bool {
		return strings.Contains(c, commentMarker) && strings.Contains(c, removedComment) && strings.Contains(c, reason)
	})
	labeled, err := s.r.labeled(ctx, p.Number)
	if err != nil {
		return false, "", err
	}
	return commented && !labeled, fmt.Sprintf("#%d removal comment naming %q: %v, labeled: %v", p.Number, reason, commented, labeled), nil
}

// all combines checks; it holds when every one does.
func all(checks ...func(context.Context) (bool, string, error)) func(context.Context) (bool, string, error) {
	return func(ctx context.Context) (bool, string, error) {
		for _, check := range checks {
			ok, detail, err := check(ctx)
			if err != nil || !ok {
				return false, detail, err
			}
		}
		return true, "", nil
	}
}

func (s *scenarioRun) onMainCheck(path string, want bool) func(context.Context) (bool, string, error) {
	return func(ctx context.Context) (bool, string, error) {
		got, err := s.onMain(ctx, path)
		return got == want, fmt.Sprintf("%s on main: %v", path, got), err
	}
}

func (s *scenarioRun) landedCheck(p pull) func(context.Context) (bool, string, error) {
	return func(ctx context.Context) (bool, string, error) { return s.landed(ctx, p) }
}

func (s *scenarioRun) removedCheck(p pull, reason string) func(context.Context) (bool, string, error) {
	return func(ctx context.Context) (bool, string, error) { return s.removed(ctx, p, reason) }
}

// scenarioMerged: two harmless changes land, and main is the commit the queue tested.
func scenarioMerged(ctx context.Context, s *scenarioRun) error {
	a, err := s.open(ctx, "a", s.harmless("a"))
	if err != nil {
		return err
	}
	b, err := s.open(ctx, "b", s.harmless("b"))
	if err != nil {
		return err
	}
	if err := s.enqueue(ctx, a, b); err != nil {
		return err
	}
	err = s.until(ctx, "both changes on main and both PRs shown merged", all(
		s.onMainCheck(s.path("a"), true), s.onMainCheck(s.path("b"), true), s.landedCheck(a), s.landedCheck(b)))
	if err != nil {
		return err
	}
	main, err := s.r.head(ctx, sandboxBase)
	if err != nil {
		return err
	}
	tested, err := s.r.lastBatchHead(ctx)
	if err != nil {
		return err
	}
	if main != tested {
		return fmt.Errorf("main is %s, but the last batch head the queue recorded is %s", main, tested)
	}
	return nil
}

// scenarioCulprit: the middle change breaks a test; it is removed and the other two land.
func scenarioCulprit(ctx context.Context, s *scenarioRun) error {
	a, err := s.open(ctx, "a", s.harmless("a"))
	if err != nil {
		return err
	}
	b, err := s.open(ctx, "b", s.containing("b", "BROKEN"))
	if err != nil {
		return err
	}
	c, err := s.open(ctx, "c", s.harmless("c"))
	if err != nil {
		return err
	}
	if err := s.enqueue(ctx, a, b, c); err != nil {
		return err
	}
	err = s.until(ctx, "#b removed for suite::broken, a and c on main", all(
		s.removedCheck(b, "suite::broken"), s.onMainCheck(s.path("a"), true), s.onMainCheck(s.path("c"), true),
		s.landedCheck(a), s.landedCheck(c)))
	if err != nil {
		return err
	}
	if onMain, err := s.onMain(ctx, s.path("b")); err != nil || onMain {
		return fmt.Errorf("the culprit's file is on main (%v, error %v)", onMain, err)
	}
	return nil
}

// scenarioUndecided: three changes each add an ODD file, so the parity test fails at the tip
// and its reruns go pass, fail, pass, fail: no culprit, and all three are removed.
func scenarioUndecided(ctx context.Context, s *scenarioRun) error {
	var prs []pull
	for _, letter := range []string{"x", "y", "z"} {
		p, err := s.open(ctx, letter, s.containing(letter, "ODD"))
		if err != nil {
			return err
		}
		prs = append(prs, p)
	}
	before, err := s.r.head(ctx, sandboxBase)
	if err != nil {
		return err
	}
	if err := s.enqueue(ctx, prs...); err != nil {
		return err
	}
	var checks []func(context.Context) (bool, string, error)
	for _, p := range prs {
		checks = append(checks, s.removedCheck(p, noCulprit))
	}
	if err := s.until(ctx, "all three removed without a culprit", all(checks...)); err != nil {
		return err
	}
	after, err := s.r.head(ctx, sandboxBase)
	if err != nil {
		return err
	}
	if after != before {
		return fmt.Errorf("main moved from %s to %s", before, after)
	}
	return nil
}

// scenarioRedMain: main fails CI because a person pushed to it. A harmless change still lands,
// because its reruns fail at main too, and a later change that fixes main lands.
func scenarioRedMain(ctx context.Context, s *scenarioRun) error {
	content := "main is red\n"
	red, err := s.r.pushMain(ctx, "e2e: a person turns main red", change{"cases/main-red": &content})
	if err != nil {
		return err
	}
	err = s.until(ctx, "CI fails on the red main", func(ctx context.Context) (bool, string, error) {
		runs, err := s.r.ciRuns(ctx, red)
		if err != nil {
			return false, "", err
		}
		for _, run := range runs {
			if run.GetHeadBranch() != sandboxBase || run.GetStatus() != "completed" {
				continue
			}
			if run.GetConclusion() != "failure" {
				return false, "", fmt.Errorf("CI on the red main concluded %s", run.GetConclusion())
			}
			return true, "", nil
		}
		return false, "CI on main not finished", nil
	})
	if err != nil {
		return err
	}

	d, err := s.open(ctx, "d", s.harmless("d"))
	if err != nil {
		return err
	}
	if err := s.enqueue(ctx, d); err != nil {
		return err
	}
	if err := s.until(ctx, "#d on main", all(s.onMainCheck(s.path("d"), true), s.landedCheck(d))); err != nil {
		return err
	}
	main, err := s.r.head(ctx, sandboxBase)
	if err != nil {
		return err
	}
	runs, err := s.r.ciRuns(ctx, main)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(runs, func(r runView) bool {
		return strings.HasPrefix(r.GetHeadBranch(), "mq/batch-") && r.GetConclusion() == "failure"
	}) {
		return fmt.Errorf("no failed CI run on a batch branch for %s: #%d landed without the batch failing", main, d.Number)
	}

	e, err := s.open(ctx, "e", change{"cases/main-red": nil})
	if err != nil {
		return err
	}
	if err := s.enqueue(ctx, e); err != nil {
		return err
	}
	return s.until(ctx, "#e removed cases/main-red from main", all(s.onMainCheck("cases/main-red", false), s.landedCheck(e)))
}

// scenarioMainMoves: a person pushes to main while a batch is testing. The batch is rebuilt on
// the new main and lands, and nothing is removed.
func scenarioMainMoves(ctx context.Context, s *scenarioRun) error {
	f, err := s.open(ctx, "f", s.harmless("f"))
	if err != nil {
		return err
	}
	if err := s.enqueue(ctx, f); err != nil {
		return err
	}
	err = s.until(ctx, fmt.Sprintf("the batch holding #%d is testing", f.Number), func(ctx context.Context) (bool, string, error) {
		rec, ok, err := s.r.record(ctx, stateBranch)
		if err != nil || !ok {
			return false, "no record yet", err
		}
		member := slices.ContainsFunc(rec.Members, func(m recordMember) bool { return m.ID == f.Number })
		return rec.Phase == "testing" && member, "phase " + rec.Phase, nil
	})
	if err != nil {
		return err
	}
	driver := s.path("driver")
	content := "a person moved main\n"
	if _, err := s.r.pushMain(ctx, "e2e: a person moves main mid-batch", change{driver: &content}); err != nil {
		return err
	}
	err = s.until(ctx, "#f and the pushed commit both on main", all(
		s.onMainCheck(s.path("f"), true), s.onMainCheck(driver, true), s.landedCheck(f)))
	if err != nil {
		return err
	}
	comments, err := s.r.comments(ctx, f.Number)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(comments, func(c string) bool { return strings.Contains(c, removedComment) }) {
		return fmt.Errorf("#%d was removed from the queue", f.Number)
	}
	log, err := s.r.stateLog(ctx, 100)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(log, func(c stateCommit) bool { return strings.HasPrefix(c.Message, mainMovedLog) }) {
		return fmt.Errorf("mq/state has no %q record: the push to main did not interrupt the batch", mainMovedLog)
	}
	return nil
}

// scenarioIgnoredMove: a bot commits to an ignored path while the batch is tested. The batch
// is tested once, rebuilt on the new main without CI, and published.
func scenarioIgnoredMove(ctx context.Context, s *scenarioRun) error {
	g, err := s.open(ctx, "g", s.harmless("g"))
	if err != nil {
		return err
	}
	if err := s.enqueue(ctx, g); err != nil {
		return err
	}
	var tested string
	err = s.until(ctx, fmt.Sprintf("the batch holding #%d is testing", g.Number), func(ctx context.Context) (bool, string, error) {
		rec, ok, err := s.r.record(ctx, stateBranch)
		if err != nil || !ok {
			return false, "no record yet", err
		}
		member := slices.ContainsFunc(rec.Members, func(m recordMember) bool { return m.ID == g.Number })
		tested = rec.Head
		return rec.Phase == "testing" && member, "phase " + rec.Phase, nil
	})
	if err != nil {
		return err
	}
	pin := ignoredDir + s.name + ".txt"
	content := "a bot wrote a pin\n"
	pinned, err := s.r.pushMain(ctx, "e2e: a bot writes a pin mid-batch", change{pin: &content})
	if err != nil {
		return err
	}
	err = s.until(ctx, "#g and the pin both on main", all(
		s.onMainCheck(s.path("g"), true), s.onMainCheck(pin, true), s.landedCheck(g)))
	if err != nil {
		return err
	}
	main, err := s.r.head(ctx, sandboxBase)
	if err != nil {
		return err
	}
	if main == tested {
		return fmt.Errorf("main is the tested head %s; the rebuild on the pin was not published", tested)
	}
	commit, _, err := s.r.api.Git.GetCommit(ctx, s.r.owner, s.r.name, main)
	if err != nil {
		return err
	}
	wantParents := []string{pinned}
	if s.method == "merge" {
		wantParents = append(wantParents, g.Head)
	}
	var parents []string
	for _, p := range commit.Parents {
		parents = append(parents, p.GetSHA())
	}
	if !slices.Equal(parents, wantParents) {
		return fmt.Errorf("rebuilt commit parents %v, want %v", parents, wantParents)
	}
	oldFiles, err := s.r.treeFiles(ctx, tested)
	if err != nil {
		return err
	}
	newFiles, err := s.r.treeFiles(ctx, main)
	if err != nil {
		return err
	}
	if _, found := oldFiles[pin]; found {
		return fmt.Errorf("%s is already in the tested tree", pin)
	}
	delete(newFiles, pin)
	if !maps.Equal(oldFiles, newFiles) {
		return fmt.Errorf("rebuilt tree differs from the tested tree outside %s", pin)
	}
	runs, err := s.r.ciRuns(ctx, tested)
	if err != nil {
		return err
	}
	if len(runs) != 1 {
		return fmt.Errorf("%d CI runs on the tested head %s, want 1", len(runs), tested)
	}
	log, err := s.r.stateLog(ctx, 100)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(log, func(c stateCommit) bool { return strings.Contains(c.Message, rebuiltLog) }) {
		return fmt.Errorf("mq/state has no %q record", rebuiltLog)
	}
	comments, err := s.r.comments(ctx, g.Number)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(comments, func(c string) bool { return strings.Contains(c, removedComment) }) {
		return fmt.Errorf("#%d was removed from the queue", g.Number)
	}
	// A PR GitHub already marked merged can leave the open queue before the reporting tick.
	if s.method == "squash" && !slices.ContainsFunc(comments, func(c string) bool { return strings.Contains(c, mergedComment+" in "+main) }) {
		return fmt.Errorf("#%d has no merge comment naming main %s", g.Number, main)
	}
	return nil
}

// diagnose prints the queue's decision log and the scenario's pull request comments.
func (s *scenarioRun) diagnose(ctx context.Context) {
	r := s.r
	log, err := r.stateLog(ctx, 100)
	fmt.Fprintf(r.log, "--- %s/%s: mq/state log, oldest first\n", s.method, s.name)
	if err != nil {
		fmt.Fprintf(r.log, "    (reading mq/state: %v)\n", err)
	}
	for i := len(log) - 1; i >= 0; i-- {
		first, _, _ := strings.Cut(log[i].Message, "\n")
		fmt.Fprintf(r.log, "    %s %s\n", log[i].SHA[:12], first)
	}
	for _, p := range s.prs {
		fmt.Fprintf(r.log, "--- #%d %q comments\n", p.Number, p.Title)
		comments, err := r.comments(ctx, p.Number)
		if err != nil {
			fmt.Fprintf(r.log, "    (reading comments: %v)\n", err)
		}
		for _, c := range comments {
			fmt.Fprintf(r.log, "    %s\n", strings.ReplaceAll(strings.TrimSpace(c), "\n", "\n    "))
		}
	}
	if body, err := r.issueBody(ctx); err == nil && body != "" {
		fmt.Fprintf(r.log, "--- %q issue\n    %s\n", issueTitle, strings.ReplaceAll(strings.TrimSpace(body), "\n", "\n    "))
	}
}
