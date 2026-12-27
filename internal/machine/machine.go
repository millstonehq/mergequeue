// Package machine is the merge queue's state machine. Step is pure: it maps the stored
// record and one observation to the next record and at most one effect. The tick writes
// the next record (conditional PUT) before carrying out the effect, and every effect is
// safe to repeat, so a crash at any point resumes from the record.
//
// Termination does not depend on any forge write succeeding: every phase but Idle has a
// deadline, and the exit taken at a deadline only changes the record. Removing a PR from
// the queue is an entry in Record.Excluded; the label removal and comment that tell the
// author are reporting, done after Step and allowed to fail.
package machine

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

const Version = 1

type Phase string

const (
	Idle       Phase = "idle"       // no batch
	Building   Phase = "building"   // batch commits being pushed
	Testing    Phase = "testing"    // required runs on the batch head
	Replaying  Phase = "replaying"  // failed tests rerun at main, main+1, ... main+n
	Publishing Phase = "publishing" // landing the tested batch
)

type Member struct {
	ID   int
	Head string
}

// Exclusion keeps a PR out of batches until its head changes, its label is added again,
// or it leaves the labeled set (merged, closed or unlabeled). A changed head is then
// excluded by admit unless the label was added again.
//
// LabeledAt is the PR's label time as read when it was excluded; a later label time is a
// relabel. It is zero when no label time was read then (the read failed or returned none)
// and in records written before the field existed; those compare a label time with At.
type Exclusion struct {
	Head      string    `json:"head"`
	At        time.Time `json:"at"`
	Reason    string    `json:"reason"`
	LabeledAt time.Time `json:"labeled_at,omitzero"`
}

// Since is the time a later label time must pass to count as a relabel.
func (ex Exclusion) Since() time.Time {
	if ex.LabeledAt.IsZero() {
		return ex.At
	}
	return ex.LabeledAt
}

// Admission is the head a PR had when the queue first saw its current label. The label marks
// that head ready; a push after it means the PR is no longer ready.
type Admission struct {
	Head      string    `json:"head"`
	LabeledAt time.Time `json:"labeled_at"`
}

type Record struct {
	Version     int
	Phase       Phase
	Base        string      // main when the batch was built
	Members     []Member    // batch order
	Key         string      // BatchKey(Base, Members, the time the batch was started)
	Head        string      // batch head commit, from Testing on
	Commits     []string    // one per member, the batch commit after applying it; Head is the last
	ReplayJobs  []ReplayJob // ordered failed jobs captured when testing finishes
	ReplayRetry int         // retries after the first dispatch
	Deadline    time.Time
	Excluded    map[int]Exclusion
	// Candidate is the tested batch rebuilt on a main that moved only at ignored paths. It
	// is set only in Publishing, and is what main is fast-forwarded to. Base, Head, Commits
	// and Key stay the tested values.
	Candidate *Candidate
	// Admitted holds an entry for every labeled PR in the last successful observation.
	Admitted map[int]Admission
}

// Candidate is the batch's commits rebuilt on Base, without CI.
type Candidate struct {
	Base    string
	Head    string
	Commits []string
}

// CandidateResult is the result of the DoCandidate effect. Rejected says why the rebuild
// cannot be published: a conflict, an unreadable tree, or a file outside the ignored paths
// that differs from the tested tree.
type CandidateResult struct {
	Base     string
	Head     string
	Commits  []string
	Rejected string
}

// Change is an open PR carrying the queue label.
type Change struct {
	ID        int
	Head      string
	LabeledAt time.Time
	Readiness Readiness
}

type Readiness struct {
	State  CheckState
	Reason string
}

type CheckState int

const (
	Unread CheckState = iota
	Ready
	Pending
	Red
)

type RunState string

const (
	RunUnknown RunState = ""     // the tick could not read the runs
	RunNone    RunState = "none" // the runs were read and none exists
	RunRunning RunState = "running"
	RunPassed  RunState = "passed" // every required workflow ran and passed
	RunFailed  RunState = "failed" // a required workflow failed or finished without running
)

// Build is the result of the Build effect for Record.Key.
type Build struct {
	Head     string   // pushed batch head
	Commits  []string // one per member, in order; the last is Head
	Conflict int      // member id whose commit could not be applied
	// AlreadyMerged is a member id whose squash commit would leave the tree unchanged:
	// main already has its change.
	AlreadyMerged int
}

type VerdictKind string

const (
	VerdictMerge     VerdictKind = "merge"     // no test first fails at a member
	VerdictCulprit   VerdictKind = "culprit"   // tests first fail at Culprit
	VerdictUndecided VerdictKind = "undecided" // the reruns do not identify one
)

type Verdict struct {
	Kind    VerdictKind
	Culprit int // member id
	Tests   []string
	Missing bool // an undecided verdict has missing answers
}

// ReplayJob identifies a failed CI job and its report.
type ReplayJob struct {
	Workflow    string `json:"workflow"`
	RunID       string `json:"run_id"`
	Attempt     int    `json:"attempt"`
	Name        string `json:"name"`
	Unavailable bool   `json:"unavailable,omitempty"` // there is no rerun command
}

// Observation is what the tick read this time. Fields for other phases are ignored.
type Observation struct {
	ReadFailed   bool        // Main, changes or ancestry unavailable. Only a deadline can fire.
	ReplayJobs   []ReplayJob // Testing: failed jobs in replay order
	NoFailedJobs bool        // Testing: CI reported failure without any jobs to replay
	Now          time.Time
	Main         string
	Changes      []Change
	Build        *Build   // Building: the stored build result for Record.Key
	Runs         RunState // Testing: the batch head's required runs
	Replay       RunState // Replaying: the replay run
	Verdict      *Verdict // Replaying: computed by the tick from the slot results
	Landed       bool     // Publishing: main is not the published head but has it in its history
	// MainIgnorable: Testing, Replaying or Publishing, main is not the base but descends
	// from Base, and its tree differs from Base's only at ignored paths.
	MainIgnorable bool
	// MainBehind: Publishing, main is a proper ancestor of the base being published from.
	MainBehind bool
	Landing    *LandingResult   // Publishing: terminal result of API landing
	Candidate  *CandidateResult // Publishing: the result of DoCandidate this tick
}

// LandingResult reports the terminal outcome of publishing through a forge API.
type LandingResult struct {
	RefusedID int // zero when all members merged
	Reason    string
}

type EffectKind string

const (
	None        EffectKind = ""
	DoBuild     EffectKind = "build"        // push Base + Members as mq/batch-<key>, store Build
	StartReplay EffectKind = "start-replay" // start the replay for Head unless started
	FastForward EffectKind = "fast-forward" // publish Head via a ref update
	LandMembers EffectKind = "land-members" // merge Members in order through the forge API
	DoCandidate EffectKind = "candidate"    // rebuild Members on Base without CI, return CandidateResult
)

// Effects is every effect Step can return. Adding one changes DESIGN.md and TestEffects.
var Effects = []EffectKind{DoBuild, StartReplay, FastForward, LandMembers, DoCandidate}

type Effect struct {
	Kind    EffectKind
	Base    string
	Members []Member
	Key     string
	Head    string
	Jobs    []ReplayJob // StartReplay: all failed jobs in plan order
	Commits []string    // StartReplay: main, then one per member
}

type Config struct {
	MaxBatch     int
	ReadyWithin  time.Duration
	LandViaAPI   bool
	StartLimit   time.Duration // Building, and Testing while no required run exists
	BatchTimeout time.Duration // Testing
	ReplayLimit  time.Duration // Replaying
	PublishLimit time.Duration // Publishing
}

const (
	readExpired     = "deadline expired while reading the queue"
	buildExpired    = "the batch could not be built"
	batchExpired    = "the required runs did not finish"
	startExpired    = "no required run started on the batch branch"
	replayUndecided = "the replay did not identify a culprit"
	noVerdict       = "the replay finished without a verdict"
	landingExpired  = "the forge did not finish landing the batch"
	publishExpired  = "main could not be moved to the tested commit"
)

// Step returns the next record and the effect to carry out. Reason says why, for logs.
func Step(rec Record, obs Observation, cfg Config) (next Record, effect Effect, reason string) {
	if obs.ReadFailed {
		if rec.Phase == Idle || !obs.Now.After(rec.Deadline) {
			return rec, Effect{}, "read failed"
		}
		// Without a change list only the recorded heads are known. The next
		// successful observation lifts exclusions for changed or relabeled PRs.
		rec = clone(rec)
		const why = readExpired
		for _, m := range rec.Members {
			if _, out := rec.Excluded[m.ID]; !out {
				rec.Excluded[m.ID] = Exclusion{Head: m.Head, At: obs.Now, Reason: why}
			}
		}
		return idle(rec), Effect{}, why
	}
	rec = clone(rec)
	rec.Version = Version
	prune(&rec, obs)
	admit(&rec, obs)
	if rec.Phase == "" {
		rec.Phase = Idle
	}

	if rec.Phase != Idle && !(cfg.LandViaAPI && rec.Phase == Publishing) {
		if why := moved(rec, obs); why != "" {
			// A culprit verdict is kept whatever ended the batch.
			if v := obs.Verdict; rec.Phase == Replaying && v != nil && v.Kind == VerdictCulprit && isMember(rec, v.Culprit) {
				exclude(&rec, obs, fmt.Sprintf("broke %v", v.Tests), v.Culprit)
			}
			return idle(rec), Effect{}, why
		}
	}

	switch rec.Phase {
	case Idle:
		var members []Member
		for _, c := range eligible(rec, obs) {
			switch c.Readiness.State {
			case Red:
				rec.Excluded[c.ID] = Exclusion{Head: c.Head, At: obs.Now, Reason: c.Readiness.Reason, LabeledAt: labeledAt(obs, c.ID)}
			case Ready:
				if len(members) < cfg.MaxBatch {
					members = append(members, Member{ID: c.ID, Head: c.Head})
				}
			}
		}
		if len(members) == 0 {
			return rec, Effect{}, "idle"
		}
		rec = Record{Version: Version, Phase: Building, Base: obs.Main, Members: members,
			Key: BatchKey(obs.Main, members, obs.Now), Deadline: obs.Now.Add(cfg.StartLimit), Excluded: rec.Excluded, Admitted: rec.Admitted}
		return rec, build(rec), "build"

	case Building:
		switch {
		case obs.Build != nil && obs.Build.Conflict != 0:
			if !isMember(rec, obs.Build.Conflict) {
				return undecided(rec, obs, "the build reported a conflict outside the batch")
			}
			exclude(&rec, obs, "conflicts with main or an earlier change in the batch", obs.Build.Conflict)
			return idle(rec), Effect{}, "conflict"
		case obs.Build != nil && obs.Build.AlreadyMerged != 0:
			if !isMember(rec, obs.Build.AlreadyMerged) {
				return undecided(rec, obs, "the build reported a change outside the batch as already on main")
			}
			exclude(&rec, obs, "already on main", obs.Build.AlreadyMerged)
			return idle(rec), Effect{}, "already on main"
		case obs.Build != nil && obs.Build.Head != "" && len(obs.Build.Commits) == len(rec.Members) &&
			obs.Build.Commits[len(obs.Build.Commits)-1] == obs.Build.Head:
			rec.Phase, rec.Head, rec.Commits, rec.Deadline = Testing, obs.Build.Head, slices.Clone(obs.Build.Commits), obs.Now.Add(cfg.BatchTimeout)
			return rec, Effect{}, "built"
		case obs.Now.After(rec.Deadline):
			return undecided(rec, obs, buildExpired)
		case obs.Build != nil:
			return undecided(rec, obs, "the build returned no usable batch")
		}
		return rec, build(rec), "building"

	case Testing:
		switch obs.Runs {
		case RunPassed:
			return publish(rec, obs, cfg, "passed")
		case RunFailed:
			if obs.NoFailedJobs {
				return undecided(rec, obs, "the required runs did not finish")
			}
			rec.ReplayJobs = slices.Clone(obs.ReplayJobs)
			rec.Phase, rec.Deadline = Replaying, obs.Now.Add(cfg.ReplayLimit)
			return rec, replay(rec), "failed"
		}
		if obs.Now.After(rec.Deadline) {
			return undecided(rec, obs, batchExpired)
		}
		// The push of the batch branch starts the required runs. Testing began at
		// Deadline-BatchTimeout.
		if obs.Runs == RunNone && obs.Now.After(rec.Deadline.Add(cfg.StartLimit-cfg.BatchTimeout)) {
			return undecided(rec, obs, startExpired)
		}
		return rec, Effect{}, "testing"

	case Replaying:
		if v := obs.Verdict; v != nil {
			if v.Kind == VerdictCulprit && isMember(rec, v.Culprit) {
				exclude(&rec, obs, fmt.Sprintf("broke %v", v.Tests), v.Culprit)
				return idle(rec), Effect{}, "culprit"
			}
			if v.Kind == VerdictMerge {
				return publish(rec, obs, cfg, "replay found no culprit")
			}
			if v.Kind == VerdictUndecided && v.Missing && rec.ReplayRetry < MaxReplayAttempts-1 {
				rec.ReplayRetry++
				rec.Deadline = obs.Now.Add(cfg.ReplayLimit)
				return rec, replay(rec), "asking again for missing replay results"
			}
			return undecided(rec, obs, replayUndecided)
		}
		if obs.Now.After(rec.Deadline) || obs.Replay == RunPassed || obs.Replay == RunFailed {
			return undecided(rec, obs, noVerdict)
		}
		if obs.Replay == RunNone {
			return rec, replay(rec), "starting replay"
		}
		return rec, Effect{}, "replaying"

	case Publishing:
		if cfg.LandViaAPI {
			if result := obs.Landing; result != nil {
				landed := Landed(rec, obs, cfg)
				exclude(&rec, obs, "merged", ids(landed)...)
				if len(landed) < len(rec.Members) {
					exclude(&rec, obs, result.Reason, rec.Members[len(landed)].ID)
				}
				return idle(rec), Effect{}, result.Reason
			}
			if obs.Now.After(rec.Deadline) {
				return undecided(rec, obs, landingExpired)
			}
			return rec, apiLanding(rec), "publishing via the forge API"
		}
		base, head := target(rec)
		if landed := Landed(rec, obs, cfg); len(landed) > 0 {
			exclude(&rec, obs, "merged", ids(landed)...)
			return idle(rec), Effect{}, "merged"
		}
		if obs.Now.After(rec.Deadline) {
			return undecided(rec, obs, publishExpired)
		}
		if obs.MainBehind {
			return rec, Effect{}, "main read is behind"
		}
		if obs.Main != base {
			// moved() let this through, so main changed only at ignored paths.
			if c := obs.Candidate; c != nil && c.Base == obs.Main {
				if c.Rejected != "" {
					return idle(rec), Effect{}, c.Rejected
				}
				if len(c.Commits) != len(rec.Members) || c.Commits[len(c.Commits)-1] != c.Head {
					return idle(rec), Effect{}, "the rebuild on main returned no usable commits"
				}
				rec.Candidate = &Candidate{Base: c.Base, Head: c.Head, Commits: slices.Clone(c.Commits)}
				return rec, Effect{Kind: FastForward, Base: c.Base, Head: c.Head}, "rebuilt on main"
			}
			return rec, candidate(rec, obs), "main moved at ignored paths"
		}
		return rec, Effect{Kind: FastForward, Base: base, Head: head}, "publishing"
	}
	return idle(rec), Effect{}, "unknown phase " + string(rec.Phase)
}

// moved reports why a batch can no longer be published as tested.
func moved(rec Record, obs Observation) string {
	base, head := target(rec)
	if rec.Phase == Publishing && (obs.Main == head || obs.Landed || obs.MainBehind) {
		return ""
	}
	if obs.Main != base && !obs.MainIgnorable {
		return "main moved"
	}
	for _, m := range rec.Members {
		if !slices.ContainsFunc(obs.Changes, func(c Change) bool { return c.ID == m.ID && c.Head == m.Head }) {
			return "a member changed"
		}
	}
	return ""
}

// Landed returns the members that Step merges from rec under obs: with API landing, every
// member before the one the forge refused; otherwise every member, once main holds the tested
// commit. A merged PR may already be gone from obs.Changes, so its exclusion can be missing
// from the next record; callers that report merges use this instead.
func Landed(rec Record, obs Observation, cfg Config) []Member {
	if rec.Phase != Publishing || obs.ReadFailed {
		return nil
	}
	if cfg.LandViaAPI {
		if obs.Landing == nil {
			return nil
		}
		i := slices.IndexFunc(rec.Members, func(m Member) bool { return m.ID == obs.Landing.RefusedID })
		if i < 0 {
			i = len(rec.Members)
		}
		return slices.Clone(rec.Members[:i])
	}
	if _, head := target(rec); obs.Main == head || obs.Landed {
		return slices.Clone(rec.Members)
	}
	return nil
}

// ExplainExclusions fills in the reporting details before the tick saves the
// record. Only the previous batch still holds its deadline and failed jobs.
func (next Record) ExplainExclusions(prev Record, obs Observation, cfg Config, reason string) string {
	if next.Phase != Idle || prev.Phase == Idle {
		return reason
	}
	why := reason
	switch reason {
	case startExpired:
		why = fmt.Sprintf("%s (start_limit=%s)", reason, cfg.StartLimit)
	case readExpired, buildExpired, batchExpired, landingExpired, publishExpired:
		why = cfg.expired(prev.Phase, reason)
	case replayUndecided, noVerdict:
		// A running replay is judged at its deadline using whatever slots arrived.
		if obs.Now.After(prev.Deadline) && obs.Replay != RunPassed && obs.Replay != RunFailed {
			why = cfg.expired(Replaying, "the replay did not finish")
		}
	default:
		return reason
	}
	why = prev.withMissingReports(why)
	for id, ex := range next.Excluded {
		if ex.Reason == reason && ex != prev.Excluded[id] {
			ex.Reason = why
			next.Excluded[id] = ex
		}
	}
	return why
}

func (cfg Config) expired(phase Phase, why string) string {
	switch phase {
	case Building:
		return fmt.Sprintf("%s (start_limit=%s)", why, cfg.StartLimit)
	case Testing:
		return fmt.Sprintf("%s (batch_timeout=%s)", why, cfg.BatchTimeout)
	case Replaying:
		return fmt.Sprintf("%s (replay_limit=%s)", why, cfg.ReplayLimit)
	case Publishing:
		return fmt.Sprintf("%s (publish_limit=%s)", why, cfg.PublishLimit)
	}
	return why
}

func (rec Record) withMissingReports(why string) string {
	var missing []string
	for _, job := range rec.ReplayJobs {
		if job.Unavailable {
			name := job.Name
			if job.Workflow != "" {
				name = job.Workflow + "/" + name
			}
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		why += ". No start or finish report for " + strings.Join(missing, ", ")
	}
	return why
}

// undecided excludes every member that is still at its tested head.
func undecided(rec Record, obs Observation, why string) (Record, Effect, string) {
	exclude(&rec, obs, why, ids(rec.Members)...)
	return idle(rec), Effect{}, why
}

// publish enters Publishing. On a main that moved only at ignored paths, the batch is first
// rebuilt on it.
func publish(rec Record, obs Observation, cfg Config, why string) (Record, Effect, string) {
	rec.Phase, rec.Deadline = Publishing, obs.Now.Add(cfg.PublishLimit)
	if cfg.LandViaAPI {
		return rec, apiLanding(rec), why
	}
	if obs.Main != rec.Base {
		return rec, candidate(rec, obs), why + "; main moved at ignored paths"
	}
	return rec, Effect{Kind: FastForward, Base: rec.Base, Head: rec.Head}, why
}

func apiLanding(rec Record) Effect {
	return Effect{Kind: LandMembers, Base: rec.Base, Head: rec.Head, Members: rec.Members}
}

// target is the base main is published from and the head it is published to: the
// candidate's when there is one, otherwise the tested batch's.
func target(rec Record) (base, head string) {
	if rec.Candidate != nil {
		return rec.Candidate.Base, rec.Candidate.Head
	}
	return rec.Base, rec.Head
}

func candidate(rec Record, obs Observation) Effect {
	return Effect{Kind: DoCandidate, Base: obs.Main, Members: rec.Members, Key: rec.Key}
}

func idle(rec Record) Record {
	return Record{Version: Version, Phase: Idle, Excluded: rec.Excluded, Admitted: rec.Admitted}
}

// MaxReplayAttempts bounds the initial dispatch and retries for the entire replay.
const MaxReplayAttempts = 3

// ReplayID identifies the workflow and stored results for this attempt.
func (rec Record) ReplayID() string {
	if rec.ReplayRetry > 0 {
		return fmt.Sprintf("%s-a%d", rec.Head, rec.ReplayRetry+1)
	}
	return rec.Head
}

func replay(rec Record) Effect {
	return Effect{Kind: StartReplay, Key: rec.Key, Head: rec.ReplayID(),
		Commits: append([]string{rec.Base}, rec.Commits...), Jobs: rec.ReplayJobs}
}

func build(rec Record) Effect {
	return Effect{Kind: DoBuild, Base: rec.Base, Members: rec.Members, Key: rec.Key}
}

// exclude records the batch member's head. A culprit verdict can apply to a head
// the author has already replaced; prune lifts that exclusion before the next batch.
func exclude(rec *Record, obs Observation, reason string, idsToExclude ...int) {
	if rec.Excluded == nil {
		rec.Excluded = map[int]Exclusion{}
	}
	for _, id := range idsToExclude {
		for _, m := range rec.Members {
			i := slices.IndexFunc(obs.Changes, func(c Change) bool { return c.ID == id && c.Head == m.Head })
			if m.ID == id && i >= 0 {
				rec.Excluded[id] = Exclusion{Head: m.Head, At: obs.Now, Reason: reason, LabeledAt: obs.Changes[i].LabeledAt}
			}
		}
	}
}

// prune lifts exclusions whose PR left the labeled set, moved its head or was relabeled after
// it was excluded.
func prune(rec *Record, obs Observation) {
	for id, ex := range rec.Excluded {
		i := slices.IndexFunc(obs.Changes, func(c Change) bool { return c.ID == id })
		if i < 0 || obs.Changes[i].Head != ex.Head || obs.Changes[i].LabeledAt.After(ex.Since()) {
			delete(rec.Excluded, id)
		}
	}
}

// labeledAt is the label time obs read for the change, zero when it read none.
func labeledAt(obs Observation, id int) time.Time {
	if i := slices.IndexFunc(obs.Changes, func(c Change) bool { return c.ID == id }); i >= 0 {
		return obs.Changes[i].LabeledAt
	}
	return time.Time{}
}

// admit records the head of each newly labeled or relabeled PR, and excludes a PR whose head
// changed since: a push means it is no longer ready. Only a label time later than the admitted one
// admits a new head; an unknown (zero) or older one keeps the previous admission.
func admit(rec *Record, obs Observation) {
	admitted := make(map[int]Admission, len(obs.Changes))
	for _, c := range obs.Changes {
		a, ok := rec.Admitted[c.ID]
		if !ok && !c.LabeledAt.IsZero() || ok && c.LabeledAt.After(a.LabeledAt) {
			admitted[c.ID] = Admission{Head: c.Head, LabeledAt: c.LabeledAt}
			continue
		}
		if !ok {
			continue
		}
		admitted[c.ID] = a
		if _, out := rec.Excluded[c.ID]; !out && a.Head != c.Head {
			rec.Excluded[c.ID] = Exclusion{Head: c.Head, At: obs.Now, Reason: "pushed after it was labeled", LabeledAt: c.LabeledAt}
		}
	}
	rec.Admitted = admitted
}

// Candidates previews the same admissions Step will make, including new labels.
func Candidates(rec Record, obs Observation) []Change {
	rec = clone(rec)
	prune(&rec, obs)
	admit(&rec, obs)
	return eligible(rec, obs)
}

func eligible(rec Record, obs Observation) []Change {
	var queue []Change
	for _, c := range obs.Changes {
		a, admitted := rec.Admitted[c.ID]
		if _, out := rec.Excluded[c.ID]; !out && admitted && a.Head == c.Head {
			c.LabeledAt = a.LabeledAt
			queue = append(queue, c)
		}
	}
	slices.SortFunc(queue, func(a, b Change) int {
		return cmp.Or(a.LabeledAt.Compare(b.LabeledAt), cmp.Compare(a.ID, b.ID))
	})
	return queue
}

// isMember is the check every result that names a change must pass: a result that names
// no member of the batch cannot remove anything from the queue, so it is undecided.
func isMember(rec Record, id int) bool {
	return slices.ContainsFunc(rec.Members, func(m Member) bool { return m.ID == id })
}

func ids(members []Member) []int {
	var out []int
	for _, m := range members {
		out = append(out, m.ID)
	}
	return out
}

func clone(rec Record) Record {
	rec.Members = slices.Clone(rec.Members)
	rec.Commits = slices.Clone(rec.Commits)
	if rec.Candidate != nil {
		c := *rec.Candidate
		c.Commits = slices.Clone(c.Commits)
		rec.Candidate = &c
	}
	excluded := make(map[int]Exclusion, len(rec.Excluded))
	for k, v := range rec.Excluded {
		excluded[k] = v
	}
	rec.Excluded = excluded
	rec.Admitted = maps.Clone(rec.Admitted)
	return rec
}

// BatchBranch is the branch a batch with this key is pushed to.
func BatchBranch(key string) string { return "mq/batch-" + key[:16] }

// BatchKey hashes main, each member's id and head in batch order, and the time the batch was
// started. The time makes every attempt a new key, so a batch tried again after an exclusion is
// lifted gets new commits and is tested again rather than judged by the earlier attempt's runs.
func BatchKey(base string, members []Member, started time.Time) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%d:%s", started.UTC().Format(time.RFC3339Nano), len(base), base)
	for _, m := range members {
		fmt.Fprintf(h, "%d:%d:%s", m.ID, len(m.Head), m.Head)
	}
	return hex.EncodeToString(h.Sum(nil))
}

type TestResult string

const (
	Pass     TestResult = "pass"
	Fail     TestResult = "fail"
	Absent   TestResult = "absent"
	NotFound TestResult = "not_found"
)

// JobResults keeps test ids local to one job, even when another job runs the same tests.
type JobResults struct {
	Tests []string
	Slots []map[string]TestResult // main, then each batch commit in order
}

// JudgeReplay combines job verdicts in batch order. Only a missing answer
// from a job with a rerun command can justify another attempt.
func (rec Record) JudgeReplay(results []JobResults, mainFailed bool) Verdict {
	if len(results) == 0 || (len(rec.ReplayJobs) > 0 && len(results) != len(rec.ReplayJobs)) {
		return Verdict{Kind: VerdictUndecided, Missing: slices.ContainsFunc(rec.ReplayJobs, func(j ReplayJob) bool { return !j.Unavailable })}
	}
	verdict := Verdict{Kind: VerdictMerge}
	earliest := len(rec.Members)
	for i, job := range results {
		v := Judge(job.Tests, job.Slots, rec.Members, mainFailed)
		switch v.Kind {
		case VerdictCulprit:
			position := slices.IndexFunc(rec.Members, func(m Member) bool { return m.ID == v.Culprit })
			if position < earliest {
				earliest, verdict = position, v
			}
		case VerdictUndecided:
			if verdict.Kind != VerdictCulprit {
				verdict.Kind = VerdictUndecided
				if v.Missing && len(rec.ReplayJobs) > 0 && !rec.ReplayJobs[i].Unavailable {
					verdict.Missing = true
				}
			}
		}
	}
	return verdict
}

// Judge evaluates one failed job's replay. A job without failing test ids counts
// as one test. Slot k is main plus the first k members. A nil slot never reported.
//
// A complete test must be present at the tip. A failure at main is reliable only
// if main's own required runs failed, in which case no member is blamed.
// Otherwise a passing tip clears the test. The earliest suspect across tests
// wins, even if another test is missing an answer.
func Judge(tests []string, slots []map[string]TestResult, members []Member, mainFailed bool) Verdict {
	verdict := Verdict{Kind: VerdictUndecided, Tests: tests}
	if len(tests) == 0 || len(slots) != len(members)+1 {
		verdict.Missing = true
		return verdict
	}
	culprit := len(slots)
	var suspects []string
	invalid := false
	for _, test := range tests {
		if slices.ContainsFunc(slots, func(slot map[string]TestResult) bool {
			return !Answered(slot[test])
		}) {
			verdict.Missing = true
			continue
		}
		if slots[len(slots)-1][test] == NotFound {
			invalid = true
			continue
		}
		if slots[0][test] == Fail {
			if !mainFailed {
				invalid = true
			}
			continue
		}
		first := len(slots) - 1
		if slots[first][test] == Pass {
			continue
		}
		// Trace the final run of failures back to the member after the
		// last slot where the test passed or did not exist.
		for first > 1 && slots[first-1][test] == Fail {
			first--
		}
		if first < culprit {
			culprit = first
			suspects = nil
		}
		if first == culprit {
			suspects = append(suspects, test)
		}
	}
	if invalid {
		return verdict
	}

	if culprit == len(slots) {
		if verdict.Missing {
			return verdict
		}
		return Verdict{Kind: VerdictMerge, Tests: tests}
	}
	return Verdict{Kind: VerdictCulprit, Culprit: members[culprit-1].ID, Tests: suspects}
}

// Answered reports whether a replay established a test's result or absence at a commit.
func Answered(r TestResult) bool { return r == Pass || r == Fail || r == NotFound }
