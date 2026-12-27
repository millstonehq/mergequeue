package gitlabci

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/machine"
)

var (
	head  = strings.Repeat("a", 40)
	other = strings.Repeat("b", 40)
)

const branch = "mq/batch-0123456789abcdef"

func TestRunsOnlyOnTheBatchBranch(t *testing.T) {
	f := newFake(t)
	f.addPipeline(1, "main", head, "success", "push", "")
	f.addPipeline(2, "mq/batch-draft", head, "success", "push", "")
	f.addPipeline(3, branch, other, "success", "push", "")
	f.addPipeline(4, branch+"-copy", head, "success", "push", "")
	got, err := f.adapter("unit").Runs(t.Context(), head)
	if err != nil || !reflect.DeepEqual(got, ci.Runs{State: machine.RunNone}) || len(f.writes()) != 0 {
		t.Fatalf("Runs = %+v, %v, writes %v, want none", got, err, f.writes())
	}
}

func TestRunsMissingRequiredJob(t *testing.T) {
	for _, tc := range []struct {
		status string
		lint   bool
		want   machine.RunState
	}{
		{"failed", false, machine.RunFailed},
		{"canceled", true, machine.RunFailed},
		{"skipped", false, machine.RunFailed},
		{"success", true, machine.RunFailed},
		{"running", true, machine.RunRunning},
	} {
		t.Run(tc.status, func(t *testing.T) {
			f := newFake(t)
			f.addPipeline(10, branch, head, "running", "push", "")
			f.addPipeline(11, branch, head, tc.status, "push", "")
			if tc.lint {
				f.addJob(11, 1, "lint", "success")
			}
			got, err := f.adapter("unit", "lint").Runs(t.Context(), head)
			want := ci.Runs{State: tc.want, URL: "https://example.test/pipelines/11"}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("Runs = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

func TestRunsMissingShardPreventsPartialReplay(t *testing.T) {
	f := newFake(t)
	f.addPipeline(10, branch, head, "failed", "push", "")
	f.addJob(10, 1, "unit 1/2", "failed")
	got, err := f.adapter("unit").Runs(t.Context(), head)
	if err != nil || got.State != machine.RunFailed || len(got.Failed) != 0 {
		t.Fatalf("Runs = %+v, %v, want failed without replay", got, err)
	}
}

func TestRunsCombinesRequiredJobs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
		want   machine.RunState
	}{
		{"missing", "", machine.RunRunning},
		{"pending", "pending", machine.RunRunning},
		{"manual", "manual", machine.RunRunning},
		{"passed", "success", machine.RunPassed},
		{"failed", "failed", machine.RunFailed},
		{"canceled", "canceled", machine.RunFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			f.addPipeline(20, "main", head, "success", "push", "")
			f.addPipeline(19, "docs", head, "success", "push", "")
			pipelineStatus := "failed"
			if tc.status == "" {
				pipelineStatus = "running"
			}
			f.addPipeline(10, branch, head, pipelineStatus, "api", "combined")
			f.addJob(10, 1, "lint", "success")
			f.addJob(10, 2, "unit 1/2", "success")
			if tc.status != "" {
				f.addJob(10, 3, "unit 2/2", tc.status)
			}
			f.addJob(10, 4, "unit docs", "failed")
			f.addJob(10, 5, "unit docs", "failed")
			got, err := f.adapter("unit", "lint").Runs(t.Context(), head)
			want := ci.Runs{State: tc.want, URL: "https://example.test/pipelines/10"}
			if tc.want == machine.RunFailed {
				want.Failed = []ci.Job{{Workflow: "unit", RunID: "10", Attempt: 1, Name: "unit 2/2"}}
			}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("Runs = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

func TestRunsWaitsForAllRequiredJobs(t *testing.T) {
	for _, status := range []string{"", "running", "scheduled", "canceling", "waiting_for_resource"} {
		f := newFake(t)
		f.addPipeline(10, branch, head, "running", "push", "")
		f.addJob(10, 1, "unit", "failed")
		if status != "" {
			f.addJob(10, 2, "lint", status)
		}
		got, err := f.adapter("unit", "lint").Runs(t.Context(), head)
		if err != nil || got.State != machine.RunRunning || got.Failed != nil {
			t.Errorf("lint %q: Runs = %+v, %v, want running without failures", status, got, err)
		}
	}
}

func TestRunsCountsAllExecutionsByShard(t *testing.T) {
	f := newFake(t)
	f.addPipeline(42, branch, head, "failed", "push", "")
	f.addJob(42, 1, "unit 1/2", "failed")
	f.addJob(42, 2, "unit 2/2", "success")
	f.addJob(42, 3, "lint", "success")
	f.addJob(42, 4, "unit 1/2", "failed") // automatic retry
	f.addJob(42, 5, "unit 1/2", "success")
	f.addJob(42, 6, "unit 2/2", "failed")["failure_reason"] = "script_failure"
	got, err := f.adapter("unit", "lint").Runs(t.Context(), head)
	want := ci.Runs{State: machine.RunFailed, URL: "https://example.test/pipelines/42",
		Failed: []ci.Job{{Workflow: "unit", RunID: "42", Attempt: 2, Name: "unit 2/2"}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Runs = %+v, %v, want %+v", got, err, want)
	}
}

func TestRunsCountsAttemptsOnlyInNewestPipeline(t *testing.T) {
	f := newFake(t)
	f.addPipeline(10, branch, head, "failed", "push", "")
	f.addJob(10, 1, "unit", "failed")
	f.cutShort = "/pipelines/10/jobs"
	f.addJob(10, 2, "unit", "failed")
	f.addJob(10, 3, "unit", "failed")
	f.addPipeline(11, branch, head, "failed", "web", "")
	f.addJob(11, 4, "unit", "failed")
	f.addJob(11, 5, "lint", "success")
	got, err := f.adapter("unit", "lint").Runs(t.Context(), head)
	want := ci.Runs{State: machine.RunFailed, URL: "https://example.test/pipelines/11",
		Failed: []ci.Job{{Workflow: "unit", RunID: "11", Attempt: 1, Name: "unit"}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Runs = %+v, %v, want %+v", got, err, want)
	}
}

func TestSkippedJobKeepsTheFailedRequiredPrerequisite(t *testing.T) {
	f := newFake(t)
	f.addPipeline(10, branch, head, "failed", "api", "combined")
	f.addJob(10, 1, "build", "failed")["failure_reason"] = "script_failure"
	f.addJob(10, 2, "unit", "skipped")
	got, err := f.adapter("build", "unit").Runs(t.Context(), head)
	want := []ci.Job{{Workflow: "build", RunID: "10", Attempt: 1, Name: "build"}}
	if err != nil || got.State != machine.RunFailed || !slices.Equal(got.Failed, want) {
		t.Fatalf("Runs = %+v, %v, want only the failed build", got, err)
	}
}

func TestRunsReportsAllFailedRequiredJobs(t *testing.T) {
	f := newFake(t)
	f.addPipeline(10, branch, head, "failed", "push", "")
	reasons := []string{"script_failure", "runner_system_failure", "job_execution_timeout", "unknown_reason"}
	var want []ci.Job
	for i, name := range reasons {
		f.addJob(10, i+1, name, "failed")["failure_reason"] = name
		want = append(want, ci.Job{Workflow: name, RunID: "10", Attempt: 1, Name: name})
	}
	got, err := f.adapter(reasons...).Runs(t.Context(), head)
	if err != nil || got.State != machine.RunFailed || !slices.Equal(got.Failed, want) {
		t.Errorf("Runs = %+v, %v, want %v", got, err, want)
	}
}

func TestRunsRejectsAllowFailure(t *testing.T) {
	f := newFake(t)
	f.addPipeline(10, branch, head, "success", "push", "")
	f.addJob(10, 1, "unit", "success")["allow_failure"] = true
	got, err := f.adapter("unit").Runs(t.Context(), head)
	if err == nil || !strings.Contains(err.Error(), "allow_failure") || got.State != machine.RunUnknown {
		t.Fatalf("Runs = %+v, %v, want allow_failure error", got, err)
	}
}

func TestCutShortListsNeverGiveAVerdict(t *testing.T) {
	for _, path := range []string{"/pipelines", "/pipelines/10/jobs"} {
		f := newFake(t)
		f.cutShort = path
		f.addPipeline(10, branch, head, "success", "push", "")
		f.addPipeline(9, "main", head, "success", "push", "")
		f.addPipeline(8, "docs", head, "success", "push", "")
		f.addJob(10, 1, "unit", "failed")
		f.addJob(10, 2, "unit", "success")
		f.addJob(10, 3, "lint", "success")
		g := f.adapter("unit", "lint")
		if got, err := g.Runs(t.Context(), head); err == nil || !reflect.DeepEqual(got, ci.Runs{}) {
			t.Errorf("%s: partial Runs = %+v, %v, want unknown and error", path, got, err)
		}
	}
}

func TestNewValidatesRequiredJobsAndProject(t *testing.T) {
	f := newFake(t)
	for _, required := range [][]string{nil, {""}, {"unit", "unit"}, {"unit 1/2", "unit"}, {"unit", "unit 2/2"}} {
		if _, err := New(f.config(required...)); err == nil {
			t.Errorf("accepted missing or overlapping required jobs %q", required)
		}
	}
	cfg := f.config("unit")
	cfg.Project = "131"
	if _, err := New(cfg); err != nil {
		t.Fatalf("numeric project ID: %v", err)
	}
	cfg.Project = "app"
	if _, err := New(cfg); err == nil {
		t.Error("accepted a project with no namespace")
	}
}

func TestNewProtectsCredentials(t *testing.T) {
	cfg := newFake(t).config("unit")
	for _, base := range []string{"http://gitlab.example.org", "https://user@gitlab.example.org", "https://gitlab.example.org/?query"} {
		cfg.BaseURL = base
		if _, err := New(cfg); err == nil || strings.Contains(err.Error(), cfg.Token) {
			t.Error("expected a safe error for an invalid URL")
		}
	}
	cfg.BaseURL, cfg.Token = "https://gitlab.example.org", ""
	if _, err := New(cfg); err == nil {
		t.Error("accepted an empty API token")
	}
}
