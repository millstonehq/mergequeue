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
	mu          sync.Mutex
	main        string
	mainLog     []string // every value main took
	parents     map[string]string
	records     map[string][]byte // commit -> record data
	state       string            // mq/state head commit
	changes     []machine.Change
	conflict    int // member id whose build conflicts
	builds      int
	failReport  bool
	reports     int
	runs        map[string]machine.RunState // head -> state
	failed      map[string]bool             // head -> required runs fail
	replays     map[string]bool
	verdict     func(head string) ([]string, []map[string]machine.TestResult)
	n           int
	issue       string                       // the queue issue's last body
	calls       []string                     // every forge and CI call, and every record written, in order
	files       map[string]map[string]string // commit -> the files it changes ("" deletes)
	memberFiles map[int]map[string]string    // files each change's commit writes
	candidates  int
	// candidateFiles replaces memberFiles when a change is rebuilt on a moved main: git carries
	// main's edit of a file into the file a change renamed it to.
	candidateFiles map[int]map[string]string
	pushOnFF       []string                // a bot pushes each of these to pins/a.txt as a fast-forward is attempted
	comments       map[int]string          // the last comment on each change
	closed         map[int]bool            // changes the queue closed
	statuses       map[string]forge.Status // the last "merge queue" status on each head
	pushed         map[string]bool         // commits put on main by someone other than the queue
}

func (h *fakeHub) call(format string, args ...any) {
	h.calls = append(h.calls, fmt.Sprintf(format, args...))
}

func newHub(changes ...machine.Change) *fakeHub {
	return &fakeHub{main: "m0", mainLog: []string{"m0"}, parents: map[string]string{}, records: map[string][]byte{},
		changes: changes, runs: map[string]machine.RunState{}, failed: map[string]bool{}, replays: map[string]bool{},
		files: map[string]map[string]string{"m0": {"src/base.go": "0", "pins/a.txt": "0"}}, memberFiles: map[int]map[string]string{},
		candidateFiles: map[int]map[string]string{}, comments: map[int]string{}, closed: map[int]bool{}, statuses: map[string]forge.Status{}, pushed: map[string]bool{}}
}

func (h *fakeHub) Main(context.Context) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.call("Main")
	return h.main, nil
}

func (h *fakeHub) Changes(context.Context) ([]forge.Change, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.call("Changes")
	var changes []forge.Change
	for _, c := range h.changes {
		c.Readiness = machine.Readiness{}
		changes = append(changes, forge.Change{Change: c, QueueStatus: h.statuses[c.Head]})
	}
	return changes, nil
}

func (h *fakeHub) ReadRecord(context.Context) ([]byte, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.call("ReadRecord")
	if h.state == "" {
		return nil, "", nil
	}
	return h.records[h.state], h.state, nil
}

func (h *fakeHub) WriteRecord(_ context.Context, data []byte, prev, _ string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.call("WriteRecord %s\n%s", prev, data)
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
	h.call("BuildBatch %s %v", base, members)
	h.builds++
	build := h.buildOn(base, members)
	if build.Head != "" && h.runs[build.Head] == machine.RunUnknown { // the push of the batch branch starts the required runs
		h.runs[build.Head] = machine.RunRunning
	}
	return build, nil
}

func (h *fakeHub) BuildCandidate(_ context.Context, key, base string, members []machine.Member, _ forge.MergeMethod) (machine.Build, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.call("BuildCandidate %s %v", base, members)
	h.candidates++
	saved := h.memberFiles
	h.memberFiles = map[int]map[string]string{}
	for id, files := range saved {
		h.memberFiles[id] = files
	}
	for id, files := range h.candidateFiles {
		h.memberFiles[id] = files
	}
	defer func() { h.memberFiles = saved }()
	return h.buildOn(base, members), nil
}

// buildOn chains one commit per member on base, each writing the member's files (by default
// src/<id>.go holding its head).
func (h *fakeHub) buildOn(base string, members []machine.Member) machine.Build {
	var commits []string
	tip := base
	for _, m := range members {
		if m.ID == h.conflict {
			return machine.Build{Conflict: m.ID}
		}
		next := fmt.Sprintf("%s+%d", tip, m.ID)
		h.parents[next], tip = tip, next
		files := h.memberFiles[m.ID]
		if files == nil {
			files = map[string]string{fmt.Sprintf("src/%d.go", m.ID): m.Head}
		}
		h.files[next] = files
		commits = append(commits, next)
	}
	return machine.Build{Head: tip, Commits: commits}
}

func (h *fakeHub) Tree(_ context.Context, commit string) ([]forge.Entry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.call("Tree %s", commit)
	var chain []string
	for c := commit; c != ""; c = h.parents[c] {
		chain = append(chain, c)
	}
	tree := map[string]string{}
	for _, c := range slices.Backward(chain) {
		for path, content := range h.files[c] {
			if content == "" {
				delete(tree, path)
			} else {
				tree[path] = content
			}
		}
	}
	var out []forge.Entry
	for path, content := range tree {
		out = append(out, forge.Entry{Path: path, Mode: "100644", Type: "blob", SHA: content})
	}
	return out, nil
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
	h.call("Contains %s %s", ancestor, descendant)
	return h.descends(descendant, ancestor), nil
}

// push moves main to a new commit on top of it, as a bot or a person pushing to main does.
// files are what the commit changes.
func (h *fakeHub) push(name string, files ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.parents[name], h.main = h.main, name
	h.mainLog = append(h.mainLog, name)
	h.pushed[name] = true
	h.files[name] = map[string]string{}
	for _, f := range files {
		h.files[name][f] = name
	}
}

func (h *fakeHub) FastForward(_ context.Context, base, head string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.call("FastForward %s %s", base, head)
	if len(h.pushOnFF) > 0 {
		name := h.pushOnFF[0]
		h.pushOnFF = h.pushOnFF[1:]
		h.parents[name], h.main = h.main, name
		h.mainLog = append(h.mainLog, name)
		h.files[name] = map[string]string{"pins/a.txt": name}
		h.pushed[name] = true
	}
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
	h.call("report")
	h.reports++
	if h.failReport {
		return errors.New("422 Invalid request")
	}
	return nil
}

func (h *fakeHub) SetStatus(_ context.Context, sha string, s forge.Status) error {
	if err := h.reporting(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.statuses[sha] = s
	return nil
}
func (h *fakeHub) Comment(_ context.Context, id int, _, body string) error {
	if err := h.reporting(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.comments[id] = body
	return nil
}
func (h *fakeHub) Close(_ context.Context, id int) error {
	if err := h.reporting(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed[id] = true
	return nil
}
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
	h.call("Runs %s", head)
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

func (h *fakeHub) StartReplay(_ context.Context, _, head string, commits []string, failed []ci.Job) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.call("StartReplay %s %v", head, commits)
	if len(failed) == 0 {
		return errors.New("replay started without failed jobs")
	}
	h.replays[head] = true
	return nil
}

func (h *fakeHub) Replay(_ context.Context, _, head string) (ci.Replay, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.call("Replay %s", head)
	if h.replays[head] {
		return ci.Replay{State: machine.RunPassed}, nil
	}
	return ci.Replay{State: machine.RunNone}, nil
}

func (h *fakeHub) Cancel(context.Context, string) error { return h.reporting() }
func (h *fakeHub) Redispatch(context.Context) error     { return nil }

func (h *fakeHub) slots(_ context.Context, head string) ([]machine.JobResults, error) {
	if h.verdict == nil {
		return nil, errors.New("no replay results")
	}
	tests, slots := h.verdict(head)
	return []machine.JobResults{{Tests: tests, Slots: slots}}, nil
}

func (h *fakeHub) Readiness(_ context.Context, head machine.Member) (forge.Checks, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.call("Readiness")
	for _, c := range h.changes {
		if c.ID == head.ID && c.Head == head.Head {
			if c.Readiness.State == machine.Unread {
				return forge.Checks{Result: machine.Readiness{State: machine.Pending}}, nil
			}
			return forge.Checks{Result: c.Readiness}, nil
		}
	}
	return forge.Checks{}, fmt.Errorf("missing head")
}
