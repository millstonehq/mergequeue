// Package core holds the queue's decision logic. It does no I/O: Decide maps a Snapshot to
// one Action, and Judge maps replay slot results to one Verdict. DESIGN.md defines both
// tables; the tests in this package check every row.
package core

import "time"

// Change is a pull request or merge request carrying the queue label.
type Change struct {
	ID         int
	Head       string    // head commit SHA
	LabelledAt time.Time // when the queue label was last added
	Ready      bool      // the change's own required checks passed on Head
}

// Member is a change inside a batch.
type Member struct {
	ID     int
	Head   string // the change head that was squashed into the batch
	Commit string // the squash commit on the batch branch
}

// Batch is an open batch branch.
type Batch struct {
	Key       string // BatchKey(Base, Members)
	Branch    string
	Base      string // base branch SHA the batch was built on
	Members   []Member
	CreatedAt time.Time
}

// RunState is the lifecycle state of a CI run.
type RunState string

const (
	RunQueued  RunState = "queued"
	RunRunning RunState = "running"
	RunDone    RunState = "done"
)

// Run is a CI run (a workflow run or a pipeline) for the batch branch.
type Run struct {
	ID            string
	State         RunState
	Passed        bool // meaningful when State is RunDone
	StartedAt     time.Time
	FinishedAt    time.Time
	RerunsPending bool // jobs the CI system is retrying after an infrastructure loss
}

// VerdictKind is the closed set of replay verdicts.
type VerdictKind string

const (
	VerdictCulprit   VerdictKind = "culprit"
	VerdictBaseFails VerdictKind = "base-fails"
	VerdictTipPasses VerdictKind = "tip-passes"
	VerdictUndecided VerdictKind = "undecided"
)

// Verdict is the replay's result for one failed batch run.
type Verdict struct {
	Kind    VerdictKind
	Culprit int      // index into Batch.Members, for VerdictCulprit
	Tests   []string // the failing test ids the replay ran
}

// TestResult is one test id's result at one commit.
type TestResult string

const (
	TestPass   TestResult = "pass"
	TestFail   TestResult = "fail"
	TestAbsent TestResult = "absent"
)

// Slot is the replay result at one commit: index 0 is the base, index k the base plus the
// first k members. Results holds every planned test id.
type Slot struct {
	Index   int
	Commit  string
	Results map[string]TestResult
}

// Outcome is the closed set of batch outcomes. Every outcome is recorded under the batch key.
type Outcome string

const (
	OutcomeMerged    Outcome = "merged"
	OutcomeFlake     Outcome = "flake"
	OutcomeCulprit   Outcome = "culprit"
	OutcomeUndecided Outcome = "undecided"
	OutcomeBaseFails Outcome = "base-fails"
)

// Outcomes lists every Outcome. A test asserts this list; adding to it needs the owner.
var Outcomes = []Outcome{OutcomeMerged, OutcomeFlake, OutcomeCulprit, OutcomeUndecided, OutcomeBaseFails}

// Decision is the record stored under a batch key once the batch reaches an outcome.
type Decision struct {
	Key       string
	Base      string
	Outcome   Outcome
	Members   []Member
	Ejected   []int    // change ids removed from the queue
	Tests     []string // failing tests, for culprit, undecided and flake
	CIRun     string
	ReplayRun string
	At        time.Time
}

// Config holds the mergequeue.toml settings Decide reads.
type Config struct {
	MaxBatch   int
	StartLimit time.Duration // a dispatched run must start within this
	JobTimeout time.Duration
}

// Snapshot is everything Decide reads, gathered by one observe pass.
type Snapshot struct {
	Now       time.Time
	Config    Config
	Base      string   // base branch head SHA
	Changes   []Change // labelled changes, any order
	Batch     *Batch   // nil when no batch branch is open
	BaseDrift bool     // Batch.Base != Base and every changed path matches base_drift_paths
	CI        *Run     // the batch branch's CI run, nil if none
	Replay    *Run     // the replay run for CI, nil if none
	Verdict   *Verdict // nil until the replay's verdict record exists
	Decision  *Decision
	// Decision is the record for Batch.Key when a batch is open, or for the candidate key
	// (CandidateKey) when none is.
	BaseFails bool          // a base-fails decision exists for Base
	Limit     time.Duration // 3 x the slowest of the last 20 batch CI runs + JobTimeout
}

// ActionKind is the closed set of actions a tick can take.
type ActionKind string

const (
	ActWait        ActionKind = "wait"
	ActApply       ActionKind = "apply"   // repeat a recorded decision for the candidate key
	ActBuild       ActionKind = "build"   // create the batch branch and start CI
	ActDiscard     ActionKind = "discard" // delete the batch branch, record nothing
	ActStartCI     ActionKind = "start-ci"
	ActStartReplay ActionKind = "start-replay"
	ActPublish     ActionKind = "publish" // merge every member in order, record the outcome
	ActEject       ActionKind = "eject"   // remove members from the queue, record the outcome
	ActRecord      ActionKind = "record"  // record base-fails, file or update its issue
)

// Action is what one tick does.
type Action struct {
	Kind     ActionKind
	Reason   string
	Members  []Member  // Build: the candidate members in batch order
	Eject    []int     // Eject: change ids to remove
	Outcome  Outcome   // Publish, Eject, Record
	Decision *Decision // Apply: the recorded decision being repeated
	Tests    []string  // failing tests, for issues and comments
}
