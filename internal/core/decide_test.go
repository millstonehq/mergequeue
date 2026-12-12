package core

import (
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"
)

func readySnapshot() Snapshot {
	now := time.Unix(1000, 0)
	return Snapshot{
		Now: now, Base: "base", Limit: 10 * time.Minute,
		Config: Config{MaxBatch: 2, StartLimit: time.Minute},
		Changes: []Change{
			{ID: 2, Head: "b", Ready: true},
			{ID: 1, Head: "a", Ready: true},
		},
	}
}

func openBatch(s *Snapshot) {
	members, key := CandidateKey(s.Base, s.Changes, s.Config)
	s.Batch = &Batch{Base: s.Base, Members: members, Key: key, CreatedAt: s.Now}
}

func TestDecide(t *testing.T) {
	tests := []string{"case"}
	decision := &Decision{Outcome: OutcomeCulprit, Ejected: []int{1}}
	done := func(s *Snapshot) {
		s.CI = &Run{State: RunDone, FinishedAt: s.Now}
	}
	replayed := func(s *Snapshot, kind VerdictKind) {
		done(s)
		s.Replay = &Run{State: RunDone, StartedAt: s.Now}
		s.Verdict = &Verdict{Kind: kind, Culprit: 1, Tests: tests}
	}
	cases := []struct {
		name  string
		batch bool
		edit  func(*Snapshot)
		want  Action
	}{
		{"01 base fails takes precedence", false, func(s *Snapshot) { s.BaseFails = true; s.Changes = nil }, Action{Kind: ActWait, Reason: "base fails"}},
		{"02 idle takes precedence", false, func(s *Snapshot) { s.Changes = nil; s.Decision = decision }, Action{Kind: ActWait, Reason: "idle"}},
		{"03 recorded decision", false, func(s *Snapshot) { s.Decision = decision }, Action{Kind: ActApply, Decision: decision}},
		{"04 build", false, nil, Action{Kind: ActBuild, Members: []Member{{ID: 1, Head: "a"}, {ID: 2, Head: "b"}}}},
		{"05 lost label", true, func(s *Snapshot) { s.Changes = s.Changes[:1]; s.Base = "moved" }, Action{Kind: ActDiscard, Reason: "member changed"}},
		{"05 moved member head", true, func(s *Snapshot) { s.Changes[0].Head = "new" }, Action{Kind: ActDiscard, Reason: "member changed"}},
		{"06 moved base", true, func(s *Snapshot) { s.Base = "new" }, Action{Kind: ActDiscard, Reason: "base moved"}},
		{"07 CI start expired", true, func(s *Snapshot) { s.Now = s.Now.Add(s.Config.StartLimit + 1) }, Action{Kind: ActDiscard, Reason: "CI did not start"}},
		{"08 CI start before deadline", true, nil, Action{Kind: ActStartCI}},
		{"08 CI start at deadline with permitted drift", true, func(s *Snapshot) { s.Now = s.Now.Add(s.Config.StartLimit); s.Base = "new"; s.BaseDrift = true }, Action{Kind: ActStartCI}},
		{"09 CI running", true, func(s *Snapshot) { s.CI = &Run{State: RunRunning, StartedAt: s.Now} }, Action{Kind: ActWait, Reason: "CI running"}},
		{"09 CI rerun at limit", true, func(s *Snapshot) {
			s.CI = &Run{State: RunDone, Passed: true, RerunsPending: true, StartedAt: s.Now.Add(-s.Limit)}
		}, Action{Kind: ActWait, Reason: "CI running"}},
		{"09 CI queued past limit", true, func(s *Snapshot) { s.CI = &Run{State: RunQueued}; s.Now = s.Now.Add(s.Limit + 1) }, Action{Kind: ActDiscard, Reason: "limit"}},
		{"10 completed CI passed", true, func(s *Snapshot) { done(s); s.CI.Passed = true }, Action{Kind: ActPublish, Outcome: OutcomeMerged}},
		{"11 replay start before deadline", true, done, Action{Kind: ActStartReplay}},
		{"11 replay start at deadline", true, func(s *Snapshot) { done(s); s.Now = s.Now.Add(s.Config.StartLimit) }, Action{Kind: ActStartReplay}},
		{"11 replay start expired", true, func(s *Snapshot) { done(s); s.Now = s.Now.Add(s.Config.StartLimit + 1) }, Action{Kind: ActDiscard, Reason: "replay did not start"}},
		{"12 replay running", true, func(s *Snapshot) { replayed(s, VerdictCulprit); s.Replay.State = RunRunning }, Action{Kind: ActWait, Reason: "replay running"}},
		{"12 verdict missing at limit", true, func(s *Snapshot) { replayed(s, VerdictCulprit); s.Verdict = nil; s.Now = s.Now.Add(s.Limit) }, Action{Kind: ActWait, Reason: "replay running"}},
		{"12 replay rerun past limit", true, func(s *Snapshot) {
			replayed(s, VerdictCulprit)
			s.Replay.RerunsPending = true
			s.Now = s.Now.Add(s.Limit + 1)
		}, Action{Kind: ActDiscard, Reason: "limit"}},
		{"13 culprit", true, func(s *Snapshot) { replayed(s, VerdictCulprit) }, Action{Kind: ActEject, Outcome: OutcomeCulprit, Eject: []int{2}, Tests: tests}},
		{"14 base failed", true, func(s *Snapshot) { replayed(s, VerdictBaseFails) }, Action{Kind: ActRecord, Outcome: OutcomeBaseFails, Tests: tests}},
		{"15 flake", true, func(s *Snapshot) { replayed(s, VerdictTipPasses) }, Action{Kind: ActPublish, Outcome: OutcomeFlake, Tests: tests}},
		{"16 undecided", true, func(s *Snapshot) { replayed(s, VerdictUndecided) }, Action{Kind: ActEject, Outcome: OutcomeUndecided, Eject: []int{1, 2}, Tests: tests}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := readySnapshot()
			if tc.batch {
				openBatch(&s)
			}
			if tc.edit != nil {
				tc.edit(&s)
			}
			got := Decide(s)
			if !reflect.DeepEqual(got, tc.want) || got.Decision != tc.want.Decision {
				t.Fatalf("Decide = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestCandidateKey(t *testing.T) {
	early := time.Unix(1, 0)
	late := early.Add(time.Second)
	changes := []Change{
		{ID: 1, Head: "late", LabelledAt: late, Ready: true},
		{ID: 3, Head: "second", LabelledAt: early, Ready: true},
		{ID: 4, Head: "unready"},
		{ID: 2, Head: "first", LabelledAt: early, Ready: true},
	}
	original := slices.Clone(changes)
	members, key := CandidateKey("base", changes, Config{MaxBatch: 2})
	want := []Member{{ID: 2, Head: "first"}, {ID: 3, Head: "second"}}
	if !slices.Equal(members, want) || key != BatchKey("base", want) || !slices.Equal(changes, original) {
		t.Fatalf("candidate = %v, %q, changes = %v", members, key, changes)
	}
	for _, other := range []string{
		BatchKey("new", want),
		BatchKey("base", want[:1]),
		BatchKey("base", []Member{want[1], want[0]}),
		BatchKey("base", []Member{{ID: 2, Head: "new"}, want[1]}),
		BatchKey("base", []Member{{ID: 1, Head: "first"}, want[1]}),
	} {
		if other == key {
			t.Fatalf("changed input retained key %s", key)
		}
	}
	want[0].Commit = "squash"
	if BatchKey("base", want) != key {
		t.Fatal("squash commit changed the key")
	}
}

func TestClosedSets(t *testing.T) {
	outcomes := []Outcome{"merged", "flake", "culprit", "undecided", "base-fails"}
	if !slices.Equal(Outcomes, outcomes) {
		t.Fatalf("Outcomes = %v, want %v", Outcomes, outcomes)
	}

	file, err := parser.ParseFile(token.NewFileSet(), "types.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string][]string{}
	for _, declaration := range file.Decls {
		group, ok := declaration.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST {
			continue
		}
		for _, spec := range group.Specs {
			constant := spec.(*ast.ValueSpec)
			kind, ok := constant.Type.(*ast.Ident)
			if !ok {
				continue
			}
			for _, value := range constant.Values {
				literal, ok := value.(*ast.BasicLit)
				if ok && literal.Kind == token.STRING {
					unquoted, err := strconv.Unquote(literal.Value)
					if err != nil {
						t.Fatal(err)
					}
					declared[kind.Name] = append(declared[kind.Name], unquoted)
				}
			}
		}
	}
	for kind, want := range map[string][]string{
		"ActionKind":  {"wait", "apply", "build", "discard", "start-ci", "start-replay", "publish", "eject", "record"},
		"VerdictKind": {"culprit", "base-fails", "tip-passes", "undecided"},
		"Outcome":     {"merged", "flake", "culprit", "undecided", "base-fails"},
	} {
		got := declared[kind]
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s constants = %v, want %v", kind, got, want)
		}
	}
}

func TestDecideProperties(t *testing.T) {
	random := rand.New(rand.NewSource(2602))
	kinds := []ActionKind{ActWait, ActApply, ActBuild, ActDiscard, ActStartCI, ActStartReplay, ActPublish, ActEject, ActRecord}
	verdicts := []VerdictKind{VerdictCulprit, VerdictBaseFails, VerdictTipPasses, VerdictUndecided}
	randomRun := func(now time.Time) *Run {
		switch random.Intn(5) {
		case 0:
			return nil
		case 1:
			return &Run{State: RunQueued}
		case 2:
			return &Run{State: RunRunning, StartedAt: now.Add(-time.Minute * time.Duration(random.Intn(20)))}
		default:
			return &Run{State: RunDone, Passed: random.Intn(2) == 0, RerunsPending: random.Intn(3) == 0, FinishedAt: now}
		}
	}
	for trial := 0; trial < 5000; trial++ {
		s := readySnapshot()
		s.Config.MaxBatch = random.Intn(5) - 1
		s.Changes = nil
		for id := range random.Intn(8) {
			s.Changes = append(s.Changes, Change{ID: id, Head: strconv.Itoa(random.Intn(30)), Ready: random.Intn(4) != 0})
		}
		if random.Intn(2) == 0 {
			openBatch(&s)
		}
		if random.Intn(2) == 0 {
			_, key := CandidateKey(s.Base, s.Changes, s.Config)
			s.Decision = &Decision{Key: key}
		}
		s.BaseFails = random.Intn(2) == 0
		if random.Intn(3) == 0 {
			s.Base = "moved"
			s.BaseDrift = random.Intn(2) == 0
		}
		s.CI, s.Replay = randomRun(s.Now), randomRun(s.Now)
		if random.Intn(3) != 0 {
			s.Verdict = &Verdict{Kind: verdicts[random.Intn(len(verdicts))], Culprit: random.Intn(6) - 1}
		}
		got := Decide(s)
		switch {
		case !slices.Contains(kinds, got.Kind):
			t.Fatalf("trial %d: undeclared action %q", trial, got.Kind)
		case got.Kind == ActBuild && (s.Decision != nil || s.BaseFails):
			t.Fatalf("trial %d: built on a held base or recorded key", trial)
		case got.Kind == ActPublish || got.Kind == ActEject || got.Kind == ActRecord:
			if !slices.Contains(Outcomes, got.Outcome) {
				t.Fatalf("trial %d: unrecognized recorded outcome %q", trial, got.Outcome)
			}
		}
	}
}
