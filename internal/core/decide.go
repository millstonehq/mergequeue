package core

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"time"
)

// CandidateKey returns the ready members in label order, at most cfg.MaxBatch, and their key.
// Members carry no Commit yet.
func CandidateKey(base string, changes []Change, cfg Config) ([]Member, string) {
	var ready []Change
	for _, change := range changes {
		if change.Ready {
			ready = append(ready, change)
		}
	}
	slices.SortFunc(ready, func(a, b Change) int {
		return cmp.Or(a.LabelledAt.Compare(b.LabelledAt), cmp.Compare(a.ID, b.ID))
	})
	count := min(len(ready), max(0, cfg.MaxBatch))
	var members []Member
	for _, change := range ready[:count] {
		members = append(members, Member{ID: change.ID, Head: change.Head})
	}
	return members, BatchKey(base, members)
}

// BatchKey hashes the base and each member's ID and head in batch order.
// Length prefixes keep boundaries unambiguous even for variable-length inputs.
func BatchKey(base string, members []Member) string {
	hash := sha256.New()
	fmt.Fprintf(hash, "%d:%s", len(base), base)
	for _, member := range members {
		fmt.Fprintf(hash, "%d:%d:%s", member.ID, len(member.Head), member.Head)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// Decide returns the one action for s, following the decision table in DESIGN.md.
func Decide(s Snapshot) Action {
	if s.Batch == nil {
		if s.BaseFails {
			return Action{Kind: ActWait, Reason: "base fails"}
		}
		members, _ := CandidateKey(s.Base, s.Changes, s.Config)
		if len(members) == 0 {
			return Action{Kind: ActWait, Reason: "idle"}
		}
		if s.Decision != nil {
			return Action{Kind: ActApply, Decision: s.Decision}
		}
		return Action{Kind: ActBuild, Members: members}
	}

	for _, member := range s.Batch.Members {
		if !slices.ContainsFunc(s.Changes, func(change Change) bool {
			return change.ID == member.ID && change.Head == member.Head
		}) {
			return Action{Kind: ActDiscard, Reason: "member changed"}
		}
	}
	if s.Batch.Base != s.Base && !s.BaseDrift {
		return Action{Kind: ActDiscard, Reason: "base moved"}
	}
	if s.CI == nil {
		if s.Now.Sub(s.Batch.CreatedAt) > s.Config.StartLimit {
			return Action{Kind: ActDiscard, Reason: "CI did not start"}
		}
		return Action{Kind: ActStartCI}
	}
	if runPending(s.CI) {
		return waitForRun(s, s.CI, s.Batch.CreatedAt, "CI running")
	}
	if s.CI.Passed {
		return Action{Kind: ActPublish, Outcome: OutcomeMerged}
	}
	if s.Replay == nil {
		if s.Now.Sub(s.CI.FinishedAt) > s.Config.StartLimit {
			return Action{Kind: ActDiscard, Reason: "replay did not start"}
		}
		return Action{Kind: ActStartReplay}
	}
	if runPending(s.Replay) || s.Verdict == nil {
		return waitForRun(s, s.Replay, s.CI.FinishedAt, "replay running")
	}

	switch s.Verdict.Kind {
	case VerdictCulprit:
		index := s.Verdict.Culprit
		if index >= 0 && index < len(s.Batch.Members) {
			return Action{Kind: ActEject, Outcome: OutcomeCulprit, Eject: []int{s.Batch.Members[index].ID}, Tests: s.Verdict.Tests}
		}
	case VerdictBaseFails:
		return Action{Kind: ActRecord, Outcome: OutcomeBaseFails, Tests: s.Verdict.Tests}
	case VerdictTipPasses:
		return Action{Kind: ActPublish, Outcome: OutcomeFlake, Tests: s.Verdict.Tests}
	}

	// Undecided includes a malformed verdict that cannot identify a valid culprit.
	var ids []int
	for _, member := range s.Batch.Members {
		ids = append(ids, member.ID)
	}
	return Action{Kind: ActEject, Outcome: OutcomeUndecided, Eject: ids, Tests: s.Verdict.Tests}
}

func runPending(run *Run) bool {
	return run.State != RunDone || run.RerunsPending
}

func waitForRun(s Snapshot, run *Run, fallback time.Time, reason string) Action {
	start := run.StartedAt
	if start.IsZero() {
		start = fallback
	}
	if s.Now.Sub(start) > s.Limit {
		return Action{Kind: ActDiscard, Reason: "limit"}
	}
	return Action{Kind: ActWait, Reason: reason}
}

// Judge returns the verdict for the planned tests from the slot results, following the
// verdict table in DESIGN.md. slots must hold one entry per commit, base first; a nil entry
// is a missing slot file.
func Judge(tests []string, slots []*Slot) Verdict {
	verdict := Verdict{Kind: VerdictUndecided, Tests: tests}
	if len(slots) == 0 || slices.Contains(slots, nil) {
		return verdict
	}
	for _, test := range tests {
		switch slots[len(slots)-1].Results[test] {
		case TestPass, TestFail:
		default:
			return verdict
		}
	}
	for _, test := range tests {
		if slots[0].Results[test] == TestFail {
			verdict.Kind = VerdictBaseFails
			return verdict
		}
	}

	firstFailure := len(slots)
	for _, test := range tests {
		failed := false
		for index, slot := range slots {
			switch slot.Results[test] {
			case TestFail:
				failed = true
				firstFailure = min(firstFailure, index)
			case TestPass, TestAbsent:
				if failed {
					return verdict
				}
			default:
				return verdict
			}
		}
	}
	if firstFailure == len(slots) {
		verdict.Kind = VerdictTipPasses
	} else {
		verdict.Kind = VerdictCulprit
		verdict.Culprit = firstFailure - 1
	}
	return verdict
}
