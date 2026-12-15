package actions

import (
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/machine"
)

var (
	head  = strings.Repeat("a", 40)
	other = strings.Repeat("b", 40)
)

const batchBranch = "mq/batch-0123456789abcdef"

func TestRunsCombinesRequiredWorkflows(t *testing.T) {
	t.Run("no run for any required workflow", func(t *testing.T) {
		f := newFake(t)
		f.addRun(1, "Unrelated", batchBranch, head, "completed", "failure", 1)
		f.addRun(2, "CI", batchBranch, other, "completed", "success", 1)
		got, err := f.adapter("CI", "Lint").Runs(t.Context(), head)
		if err != nil || got.State != machine.RunNone || got.Failed != nil {
			t.Fatalf("Runs = %+v, %v; want none", got, err)
		}
	})
	t.Run("one required workflow has no run yet", func(t *testing.T) {
		f := newFake(t)
		f.addRun(1, "CI", batchBranch, head, "completed", "failure", 1)
		f.addRun(2, "Lint", batchBranch, head, "completed", "success", 2)
		got, err := f.adapter("CI", "Lint", "E2E").Runs(t.Context(), head)
		if err != nil || got.State != machine.RunRunning {
			t.Fatalf("Runs = %+v, %v; want running", got, err)
		}
	})
	t.Run("one is still running", func(t *testing.T) {
		f := newFake(t)
		f.addRun(1, "CI", batchBranch, head, "completed", "failure", 1)
		f.addRun(2, "Lint", batchBranch, head, "in_progress", "", 2)
		got, err := f.adapter("CI", "Lint").Runs(t.Context(), head)
		if err != nil || got.State != machine.RunRunning {
			t.Fatalf("Runs = %+v, %v; want running", got, err)
		}
	})
	t.Run("the newest run of each workflow decides", func(t *testing.T) {
		f := newFake(t)
		f.addRun(1, "CI", batchBranch, head, "completed", "failure", 1)
		f.addRun(2, "CI", batchBranch, head, "completed", "success", 5, "event", "workflow_dispatch")
		f.addRun(3, "Lint", batchBranch, head, "completed", "success", 2)
		f.addRun(4, "Unrelated", batchBranch, head, "completed", "failure", 3)
		got, err := f.adapter("CI", "Lint").Runs(t.Context(), head)
		want := ci.Runs{State: machine.RunPassed, URL: "https://github.com/example/project/actions/runs/2"}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("Runs = %+v, %v; want %+v", got, err, want)
		}
	})
	t.Run("a skipped run did not pass", func(t *testing.T) {
		f := newFake(t)
		f.addRun(1, "CI", batchBranch, head, "completed", "skipped", 1)
		got, err := f.adapter("CI").Runs(t.Context(), head)
		if err != nil || got.State != machine.RunFailed {
			t.Fatalf("Runs = %+v, %v; want failed", got, err)
		}
	})
	t.Run("every failed job of every failed run", func(t *testing.T) {
		f := newFake(t)
		f.addRun(10, "CI", batchBranch, head, "completed", "failure", 1, "run_attempt", 2)
		f.addJob(10, "unit", "failure", 2)
		f.addJob(10, "build", "success", 1)
		f.addJob(10, "docs", "skipped", 1)
		f.addJob(10, "integration", "failure", 1) // failed in attempt 1, not rerun
		f.addRun(20, "Lint", batchBranch, head, "completed", "success", 2)
		f.addJob(20, "lint", "success", 1)
		f.addRun(30, "E2E", batchBranch, head, "completed", "cancelled", 3)
		f.addJob(30, "browser", "cancelled", 1)
		f.addJob(30, "api", "timed_out", 1)
		got, err := f.adapter("CI", "Lint", "E2E").Runs(t.Context(), head)
		want := ci.Runs{State: machine.RunFailed, URL: "https://github.com/example/project/actions/runs/10", Failed: []ci.Job{
			{Workflow: "CI", RunID: "10", Attempt: 1, Name: "integration"},
			{Workflow: "CI", RunID: "10", Attempt: 2, Name: "unit"},
			{Workflow: "E2E", RunID: "30", Attempt: 1, Name: "api"},
			{Workflow: "E2E", RunID: "30", Attempt: 1, Name: "browser"},
		}}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("Runs = %+v, %v\nwant %+v", got, err, want)
		}
	})
}

func TestStartReplayIsIdempotentAndUsesTheBaseBranch(t *testing.T) {
	f := newFake(t)
	a := f.adapter("CI")
	commits := []string{strings.Repeat("0", 40), strings.Repeat("1", 40), head}
	failed := []ci.Job{{Workflow: "CI", RunID: "10", Attempt: 2, Name: "unit"}}
	// An older replay for another head on the base branch is not this head's replay.
	f.addRun(5, "mq-replay", "main", commits[0], "completed", "success", 1,
		"event", "workflow_dispatch", "display_title", ReplayRunName(other))

	if r, err := a.Replay(t.Context(), "key", head); err != nil || r.State != machine.RunNone {
		t.Fatalf("Replay before start = %+v, %v; want none", r, err)
	}
	for range 2 {
		if err := a.StartReplay(t.Context(), "key", head, commits, failed); err != nil {
			t.Fatal(err)
		}
	}
	got := f.dispatches()
	if len(got) != 1 {
		t.Fatalf("%d replay dispatches; want 1", len(got))
	}
	d := got[0]
	if d.Path != repoPath+"/actions/workflows/mq-replay.yml/dispatches" || d.Body["ref"] != "main" || d.Body["return_run_details"] != true {
		t.Fatalf("dispatch = %+v; want the replay workflow on main", d)
	}
	inputs := d.Body["inputs"].(map[string]any)
	wantJobs := `[{"workflow":"CI","run_id":"10","attempt":2,"name":"unit"}]`
	if inputs["key"] != "key" || inputs["head"] != head || inputs["commits"] != strings.Join(commits, ",") || inputs["jobs"] != wantJobs {
		t.Fatalf("inputs = %v", inputs)
	}
	var decoded []ci.Job
	if err := json.Unmarshal([]byte(inputs["jobs"].(string)), &decoded); err != nil || !reflect.DeepEqual(decoded, failed) {
		t.Fatalf("jobs input decodes to %+v, %v", decoded, err)
	}

	r, err := a.Replay(t.Context(), "key", head)
	if err != nil || r.State != machine.RunRunning || r.URL != "https://github.com/example/project/actions/runs/9001" {
		t.Fatalf("Replay = %+v, %v; want the dispatched run, running", r, err)
	}
}

func TestStartReplayWaitsForRunName(t *testing.T) {
	f := newFake(t)
	f.firstTitle = "mq-replay"
	if err := f.adapter("CI").StartReplay(t.Context(), "key", head, []string{head}, nil); err != nil {
		t.Fatal(err)
	}
	if got := len(f.dispatches()); got != 1 {
		t.Fatalf("got %d dispatches, want one", got)
	}
}

func TestStartReplayRefusesAReplayWorkflowWithoutRunName(t *testing.T) {
	f := newFake(t)
	f.runName = func(map[string]any) string { return "mq-replay" }
	err := f.adapter("CI").StartReplay(t.Context(), "key", head, []string{head}, nil)
	if err == nil || !strings.Contains(err.Error(), "run-name") {
		t.Fatalf("StartReplay = %v; want an error naming run-name", err)
	}
	if inputs := f.dispatches()[0].Body["inputs"].(map[string]any); inputs["jobs"] != "[]" {
		t.Fatalf("jobs input for no failed jobs = %v; want []", inputs["jobs"])
	}
}

func TestReplayState(t *testing.T) {
	for _, tt := range []struct {
		status, conclusion string
		want               machine.RunState
	}{
		{"queued", "", machine.RunRunning},
		{"completed", "success", machine.RunPassed},
		{"completed", "failure", machine.RunFailed},
		{"completed", "cancelled", machine.RunFailed},
	} {
		f := newFake(t)
		f.addRun(7, "mq-replay", "main", other, tt.status, tt.conclusion, 1,
			"event", "workflow_dispatch", "display_title", ReplayRunName(head))
		f.addRun(8, "mq-replay", batchBranch, head, "completed", "success", 2,
			"event", "workflow_dispatch", "display_title", ReplayRunName(head)) // not on the base branch
		got, err := f.adapter("CI").Replay(t.Context(), "key", head)
		if err != nil || got.State != tt.want || !strings.HasSuffix(got.URL, "/7") {
			t.Errorf("%s/%s: Replay = %+v, %v; want %s", tt.status, tt.conclusion, got, err, tt.want)
		}
		if q := f.requests[0].Query; !strings.Contains(q, "branch=main") || !strings.Contains(q, "event=workflow_dispatch") {
			t.Errorf("replay lookup query %q; want branch=main and event=workflow_dispatch", q)
		}
	}
}

func TestCancel(t *testing.T) {
	f := newFake(t)
	f.addRun(1, "CI", batchBranch, head, "in_progress", "", 1)
	f.addRun(2, "Lint", batchBranch, head, "queued", "", 2)
	f.addRun(3, "E2E", batchBranch, head, "completed", "failure", 3)
	f.addRun(4, "Deploy", "main", head, "in_progress", "", 4) // main after a fast-forward
	f.addRun(5, "mq-replay", "main", other, "in_progress", "", 5,
		"event", "workflow_dispatch", "display_title", ReplayRunName(head))
	if err := f.adapter("CI").Cancel(t.Context(), head); err != nil {
		t.Fatal(err)
	}
	got := f.cancels()
	if want := []string{"2", "1", "5"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("cancelled runs %v; want %v", got, want)
	}
}

func TestRedispatch(t *testing.T) {
	f := newFake(t)
	if err := f.adapter("CI").Redispatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := f.dispatches()
	if len(got) != 1 || got[0].Path != repoPath+"/actions/workflows/mq-tick.yml/dispatches" || got[0].Body["ref"] != "main" {
		t.Fatalf("dispatches = %+v; want mq-tick on main", got)
	}
}

func TestRunsQueryFiltersByHead(t *testing.T) {
	f := newFake(t)
	if _, err := f.adapter("CI").Runs(t.Context(), head); err != nil {
		t.Fatal(err)
	}
	q, err := url.ParseQuery(f.requests[0].Query)
	if err != nil || q.Get("head_sha") != head || f.requests[0].Path != repoPath+"/actions/runs" {
		t.Fatalf("request %+v; want /actions/runs?head_sha=%s", f.requests[0], head)
	}
}
