package core

import (
	"slices"
	"strconv"
	"testing"
)

func TestJudge(t *testing.T) {
	// Each string is one test's replay history, base first.
	cases := []struct {
		name      string
		histories []string
		kind      VerdictKind
		culprit   int
	}{
		{"first culprit", []string{"pfff"}, VerdictCulprit, 0},
		{"middle culprit", []string{"ppff"}, VerdictCulprit, 1},
		{"last culprit", []string{"pppf"}, VerdictCulprit, 2},
		{"base fails despite later pass", []string{"fppp"}, VerdictBaseFails, 0},
		{"tip passes", []string{"pppp"}, VerdictTipPasses, 0},
		{"pass after failure", []string{"pfpp"}, VerdictUndecided, 0},
		{"test introduced halfway", []string{"aaff"}, VerdictCulprit, 1},
		{"test absent at tip takes precedence", []string{"fffa"}, VerdictUndecided, 0},
		{"missing slot takes precedence", []string{"f-pf"}, VerdictUndecided, 0},
		{"missing test result", []string{"p?pf"}, VerdictUndecided, 0},
		{"two failures, earlier culprit", []string{"pppf", "ppff"}, VerdictCulprit, 1},
		{"one recovering failure rules out culprit", []string{"pfff", "pfpp"}, VerdictUndecided, 0},
	}
	results := map[byte]TestResult{'p': TestPass, 'f': TestFail, 'a': TestAbsent}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tests []string
			slots := make([]*Slot, len(tc.histories[0]))
			for i := range slots {
				slots[i] = &Slot{Index: i, Results: map[string]TestResult{}}
			}
			for i, history := range tc.histories {
				test := strconv.Itoa(i)
				tests = append(tests, test)
				for j := range history {
					if history[j] == '-' {
						slots[j] = nil
					}
					if result, ok := results[history[j]]; ok && slots[j] != nil {
						slots[j].Results[test] = result
					}
				}
			}
			got := Judge(tests, slots)
			if got.Kind != tc.kind || got.Culprit != tc.culprit || !slices.Equal(got.Tests, tests) {
				t.Fatalf("Judge(%v) = %+v, want %s at %d", tc.histories, got, tc.kind, tc.culprit)
			}
		})
	}
	if got := Judge(nil, nil); got.Kind != VerdictUndecided {
		t.Fatalf("missing base slot = %s", got.Kind)
	}
	if got := Judge(nil, []*Slot{{}, {}}); got.Kind != VerdictTipPasses {
		t.Fatalf("complete replay with no failing tests = %s", got.Kind)
	}
}

func TestQueueTerminatesWithoutRebuildingCompletedKeys(t *testing.T) {
	s := readySnapshot()
	for id := 3; id <= 7; id++ {
		s.Changes = append(s.Changes, Change{ID: id, Head: strconv.Itoa(id), Ready: true})
	}
	// The first ejection is interrupted after the decision is stored. The next
	// observation sees the same candidate and must apply the record.
	script := []Outcome{OutcomeUndecided, OutcomeBaseFails, OutcomeCulprit, OutcomeFlake, OutcomeMerged}
	built := map[string]bool{}
	decisions := map[string]Decision{}
	var outcomes []Outcome
	applied, held := false, false
	remove := func(ids []int) {
		s.Changes = slices.DeleteFunc(s.Changes, func(change Change) bool {
			return slices.Contains(ids, change.ID)
		})
	}
	for tick := 0; tick < 40; tick++ {
		if s.Batch == nil {
			_, key := CandidateKey(s.Base, s.Changes, s.Config)
			record, exists := decisions[key]
			s.Decision = nil
			if exists {
				s.Decision = &record
			}
		}
		action := Decide(s)
		switch action.Kind {
		case ActBuild:
			key := BatchKey(s.Base, action.Members)
			if built[key] {
				t.Fatalf("tick %d: rebuilt %s", tick, key)
			}
			if len(outcomes) >= len(script) {
				t.Fatalf("tick %d: unexpected build after all scripted outcomes", tick)
			}
			built[key] = true
			s.Batch = &Batch{Base: s.Base, Key: key, Members: action.Members, CreatedAt: s.Now}
			s.CI = &Run{State: RunDone, Passed: script[len(outcomes)] == OutcomeMerged, FinishedAt: s.Now}
		case ActStartReplay:
			verdict := Verdict{Tests: []string{"case"}}
			switch script[len(outcomes)] {
			case OutcomeUndecided:
				verdict.Kind = VerdictUndecided
			case OutcomeBaseFails:
				verdict.Kind = VerdictBaseFails
			case OutcomeCulprit:
				verdict.Kind = VerdictCulprit
			case OutcomeFlake:
				verdict.Kind = VerdictTipPasses
			}
			s.Verdict = &verdict
			s.Replay = &Run{State: RunDone, StartedAt: s.Now}
		case ActEject, ActRecord, ActPublish:
			outcomes = append(outcomes, action.Outcome)
			decisions[s.Batch.Key] = Decision{Key: s.Batch.Key, Base: s.Base, Outcome: action.Outcome, Ejected: action.Eject}
			switch action.Kind {
			case ActEject:
				if len(outcomes) != 1 {
					remove(action.Eject)
				}
			case ActRecord:
				s.BaseFails = true
			case ActPublish:
				for _, member := range s.Batch.Members {
					remove([]int{member.ID})
				}
				s.Base = "published-" + strconv.Itoa(tick)
			}
			s.Batch, s.CI, s.Replay, s.Verdict = nil, nil, nil, nil
		case ActApply:
			applied = true
			remove(action.Decision.Ejected)
		case ActWait:
			switch action.Reason {
			case "base fails":
				held = true
				s.Base, s.BaseFails = "repaired", false
			case "idle":
				if s.Batch != nil || len(s.Changes) != 0 || len(built) != len(decisions) || !applied || !held || !slices.Equal(outcomes, script) {
					t.Fatalf("queue stopped with outcomes %v, %d builds, %d decisions, applied=%t held=%t, changes=%v",
						outcomes, len(built), len(decisions), applied, held, s.Changes)
				}
				return
			default:
				t.Fatalf("tick %d: unexpected wait %q", tick, action.Reason)
			}
		default:
			t.Fatalf("tick %d: unexpected action %+v", tick, action)
		}
	}
	t.Fatalf("queue did not terminate, outcomes = %v", outcomes)
}
