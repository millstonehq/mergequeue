package tick

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

// fakeHub is GitHub as the queue sees it: refs move only by fast-forward, as the live API
// does for refs/heads/* (422 "Update is not a fast forward").
type fakeHub struct {
	mu         sync.Mutex
	main       string
	mainLog    []string // every value main took
	parents    map[string]string
	records    map[string][]byte // commit -> record data
	state      string            // mq/state head commit
	changes    []machine.Change
	conflict   int // member id whose build conflicts
	builds     int
	failReport bool
	reports    int
	runs       map[string]machine.RunState // head -> state
	failed     map[string]bool             // head -> required runs fail
	replays    map[string]bool
	verdict    func(head string) ([]string, []map[string]machine.TestResult)
	n          int
	issue      string // the queue issue's last body
}

func newHub(changes ...machine.Change) *fakeHub {
	return &fakeHub{main: "m0", mainLog: []string{"m0"}, parents: map[string]string{}, records: map[string][]byte{},
		changes: changes, runs: map[string]machine.RunState{}, failed: map[string]bool{}, replays: map[string]bool{}}
}

func (h *fakeHub) Main(context.Context) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.main, nil
}

func (h *fakeHub) Changes(context.Context) ([]machine.Change, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.changes), nil
}

func (h *fakeHub) ReadRecord(context.Context) ([]byte, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state == "" {
		return nil, "", nil
	}
	return h.records[h.state], h.state, nil
}

func (h *fakeHub) WriteRecord(_ context.Context, data []byte, prev, _ string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if prev != h.state {
		return "", forge.ErrNotFastForward
	}
	h.n++
	commit := fmt.Sprintf("r%d", h.n)
	h.records[commit], h.parents[commit], h.state = data, prev, commit
	return commit, nil
}

func (h *fakeHub) BuildBatch(_ context.Context, key, base string, members []machine.Member, _ forge.MergeMethod) (machine.Build, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.builds++
	var commits []string
	tip := base
	for _, m := range members {
		if m.ID == h.conflict {
			return machine.Build{Conflict: m.ID}, nil
		}
		next := fmt.Sprintf("%s+%d", tip, m.ID)
		h.parents[next], tip = tip, next
		commits = append(commits, next)
	}
	if h.runs[tip] == machine.RunUnknown { // the push of the batch branch starts the required runs
		h.runs[tip] = machine.RunRunning
	}
	return machine.Build{Head: tip, Commits: commits}, nil
}

// descends reports whether c has a as an ancestor (or is a).
func (h *fakeHub) descends(c, a string) bool {
	for ; c != ""; c = h.parents[c] {
		if c == a {
			return true
		}
	}
	return false
}

func (h *fakeHub) Contains(_ context.Context, ancestor, descendant string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.descends(descendant, ancestor), nil
}

// push moves main to a new commit on top of it, as a bot or a person pushing to main does.
func (h *fakeHub) push(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.parents[name], h.main = h.main, name
	h.mainLog = append(h.mainLog, name)
}

func (h *fakeHub) FastForward(_ context.Context, base, head string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.main == head {
		return nil
	}
	if h.main != base || !h.descends(head, base) {
		return forge.ErrNotFastForward
	}
	h.main = head
	h.mainLog = append(h.mainLog, head)
	return nil
}

func (h *fakeHub) reporting() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reports++
	if h.failReport {
		return errors.New("422 Invalid request")
	}
	return nil
}

func (h *fakeHub) SetStatus(context.Context, string, forge.Status) error { return h.reporting() }
func (h *fakeHub) Comment(context.Context, int, string, string) error    { return h.reporting() }
func (h *fakeHub) Close(context.Context, int) error                      { return h.reporting() }
func (h *fakeHub) UpsertIssue(_ context.Context, _ string, body string, _ bool) error {
	if err := h.reporting(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.issue = body
	return nil
}
func (h *fakeHub) DeleteBranches(context.Context, string) error { return h.reporting() }
func (h *fakeHub) RemoveLabel(_ context.Context, id int) error {
	if err := h.reporting(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.changes = slices.DeleteFunc(h.changes, func(c machine.Change) bool { return c.ID == id })
	return nil
}

// CI.

func (h *fakeHub) Runs(_ context.Context, head string) (ci.Runs, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	state := h.runs[head]
	if state == machine.RunUnknown {
		state = machine.RunNone
	}
	if state == machine.RunRunning { // runs finish one tick after they start
		state = machine.RunPassed
		if h.failed[head] {
			state = machine.RunFailed
		}
		h.runs[head] = state
	}
	r := ci.Runs{State: state}
	if state == machine.RunFailed {
		r.Failed = []ci.Job{{Workflow: "CI", RunID: "1", Attempt: 1, Name: "test"}}
	}
	return r, nil
}

func (h *fakeHub) StartReplay(_ context.Context, _, head string, _ []string, failed []ci.Job) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(failed) == 0 {
		return errors.New("replay started without failed jobs")
	}
	h.replays[head] = true
	return nil
}

func (h *fakeHub) Replay(_ context.Context, _, head string) (ci.Replay, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.replays[head] {
		return ci.Replay{State: machine.RunPassed}, nil
	}
	return ci.Replay{State: machine.RunNone}, nil
}

func (h *fakeHub) Cancel(context.Context, string) error { return h.reporting() }
func (h *fakeHub) Redispatch(context.Context) error     { return nil }

func (h *fakeHub) slots(_ context.Context, head string) ([]string, []map[string]machine.TestResult, error) {
	if h.verdict == nil {
		return nil, nil, errors.New("no replay results")
	}
	tests, slots := h.verdict(head)
	return tests, slots, nil
}
