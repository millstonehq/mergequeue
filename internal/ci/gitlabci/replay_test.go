package gitlabci

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/machine"
	"github.com/millstonehq/mergequeue/internal/replay"
	"github.com/millstonehq/mergequeue/internal/store/dir"
)

// Drive the same report -> verdict -> dispatch -> plan path as the two pipelines.
// A stale attempt, wrong run ID or stripped shard leaves the planned command empty.
func TestReplayPlanFindsTheRetriedShardsReport(t *testing.T) {
	ctx := t.Context()
	s, err := dir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	t.Setenv("GITHUB_RUN_ID", "")
	t.Setenv("GITHUB_RUN_ATTEMPT", "")
	t.Setenv("CI_PIPELINE_ID", "31")
	t.Setenv("CI_JOB_RETRY_COUNT", "0")
	if err := replay.Report(ctx, s, []string{"--job", "unit 2/2", "--whole", "./stale"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CI_JOB_RETRY_COUNT", "1")
	if err := replay.Report(ctx, s, []string{"--job", "unit 2/2", "--whole", "./run-unit"}); err != nil {
		t.Fatal(err)
	}

	f := newFake(t)
	f.omitName = true
	f.addPipeline(31, branch, head, "failed", "push", "combined")
	f.addJob(31, 1, "unit 1/2", "success")
	f.addJob(31, 2, "unit 2/2", "failed")
	f.addJob(31, 3, "unit 1/2", "success")
	f.addJob(31, 4, "unit 2/2", "failed")
	g := f.adapter("unit")
	runs, err := g.Runs(ctx, head)
	if err != nil || runs.State != machine.RunFailed {
		t.Fatalf("Runs = %+v, %v", runs, err)
	}

	id := head + "-r2"
	commits := []string{other, strings.Repeat("c", 40), head}
	for range 2 {
		// Recreate the adapter to exercise recovery without local state.
		if err := f.adapter("unit").StartReplay(ctx, "batch", id, commits, runs.Failed); err != nil {
			t.Fatal(err)
		}
	}
	inputs := f.inputs()
	want := map[string]string{
		"MQ_REPLAY_NAME": "mq replay " + id, "MQ_KEY": "batch", "MQ_HEAD": id,
		"MQ_COMMITS": strings.Join(commits, ","),
		"MQ_JOBS":    `[{"workflow":"unit","run_id":"31","attempt":2,"name":"unit 2/2"}]`,
	}
	if !maps.Equal(inputs, want) {
		t.Fatalf("replay inputs %v, want %v", inputs, want)
	}
	for k, v := range inputs {
		t.Setenv(k, v)
	}
	var out strings.Builder
	if err := replay.Plan(ctx, s, nil, &out); err != nil || out.String() != "slots=[0,1,2]\n" {
		t.Fatalf("mq plan output %q, %v", out.String(), err)
	}
	raw, ok, err := s.Get(ctx, "replays/"+id+"/plan.json")
	var plan struct{ Jobs []struct{ Command string } }
	if err != nil || !ok || json.Unmarshal(raw, &plan) != nil || len(plan.Jobs) != 1 || plan.Jobs[0].Command != "./run-unit" {
		t.Fatalf("plan did not read reports/31/2/unit 2/2/report.json: %s, %v", raw, err)
	}
	if got, err := g.Replay(ctx, "batch", id); err != nil || got.State != machine.RunRunning || !strings.HasSuffix(got.URL, "/9001") {
		t.Fatalf("Replay = %+v, %v, want dispatched pipeline", got, err)
	}
}

func TestReportRejectsInvalidGitLabAttempt(t *testing.T) {
	t.Setenv("GITHUB_RUN_ID", "")
	t.Setenv("CI_PIPELINE_ID", "31")
	s, err := dir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, retry := range []string{"", "-1", "two"} {
		t.Setenv("CI_JOB_RETRY_COUNT", retry)
		err := replay.Report(t.Context(), s, []string{"--job", "unit", "--whole", "./run-unit"})
		if err == nil || !strings.Contains(err.Error(), "CI_JOB_RETRY_COUNT") {
			t.Errorf("retry count %q: got %v", retry, err)
		}
	}
}

func TestReplayMatchesBaseBranchAndFullReplayID(t *testing.T) {
	f := newFake(t)
	cfg := f.config("unit")
	cfg.ReplayMarker = "queue replay"
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := machine.Record{Head: head, ReplayJobs: []ci.Job{{}, {}}, ReplayRetry: 1}
	id := rec.ReplayID()
	name := "queue replay " + head + "-a2"
	f.addPipeline(1, "main", other, "success", "api", "queue replay "+head+"-r2")
	f.addPipeline(2, "main", other, "success", "api", "queue replay "+other+"-a2")
	f.addPipeline(3, "main", other, "success", "api", "queue replay "+head+"-r20")
	f.addPipeline(4, branch, head, "success", "api", name)
	f.addPipeline(5, "main", head, "success", "push", name)
	if got, err := g.Replay(t.Context(), "key", id); err != nil || got.State != machine.RunNone {
		t.Fatalf("Replay before dispatch = %+v, %v, want none", got, err)
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := g.StartReplay(t.Context(), "key", id, []string{other, head}, []ci.Job{{Name: "unit"}}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if v := f.inputs(); v["MQ_REPLAY_NAME"] != name || v["MQ_HEAD"] != id {
		t.Fatalf("replay variables %v", v)
	}
	for replayID, want := range map[string]machine.RunState{head + "-r2": machine.RunPassed, id: machine.RunRunning, head + "-a3": machine.RunNone} {
		if got, err := g.Replay(t.Context(), "key", replayID); err != nil || got.State != want {
			t.Errorf("Replay %s = %+v, %v, want %v", replayID, got, err, want)
		}
	}
}

func TestReplayUsesNewestMatchingPipeline(t *testing.T) {
	f := newFake(t)
	for i, status := range []string{"running", "success", "failed"} {
		f.addPipeline(i+1, "main", other, status, "api", "mq replay "+head)
	}
	got, err := f.adapter("unit").Replay(t.Context(), "key", head)
	if err != nil || got.State != machine.RunFailed || !strings.HasSuffix(got.URL, "/3") {
		t.Fatalf("Replay = %+v, %v, want pipeline 3 failed", got, err)
	}
}

func TestStartReplayChecksLookupAndWorkflowName(t *testing.T) {
	f := newFake(t)
	f.failOnce = "/pipelines"
	if err := f.adapter("unit").StartReplay(t.Context(), "key", head, []string{head}, nil); err == nil || len(f.writes()) != 0 {
		t.Fatalf("failed lookup: %v, writes %v, want error and no dispatch", err, f.writes())
	}
	bad := newFake(t)
	bad.wrongName = true
	if err := bad.adapter("unit").StartReplay(t.Context(), "key", head, []string{head}, nil); err == nil || !strings.Contains(err.Error(), "workflow:name") {
		t.Fatalf("wrong name: %v, want workflow:name error", err)
	}
}

func TestCancelIsScopedAndContinuesAfterAnError(t *testing.T) {
	f := newFake(t)
	f.addPipeline(1, branch, head, "pending", "push", "")
	f.addPipeline(2, branch, head, "running", "api", "combined")
	f.addPipeline(3, branch, head, "success", "api", "combined")
	f.addPipeline(4, branch, other, "running", "push", "")
	f.addPipeline(5, "main", head, "running", "push", "")
	f.addPipeline(6, "main", other, "running", "api", "mq replay "+head)
	f.addPipeline(7, "main", other, "failed", "api", "mq replay "+head+"-r2")
	f.addPipeline(8, "main", other, "running", "api", "mq replay "+other)
	f.addPipeline(9, "main", other, "running", "api", "mq replay "+head+" unrelated")
	f.failOnce = "/pipelines/2/cancel"
	if err := f.adapter("unit").Cancel(t.Context(), head); err == nil || strings.Contains(err.Error(), "test-only") {
		t.Fatal("want a redacted cancellation error")
	}
	got := f.writes()
	slices.Sort(got)
	if !slices.Equal(got, []string{"/pipelines/1/cancel", "/pipelines/2/cancel", "/pipelines/6/cancel"}) {
		t.Fatalf("canceled %v, want pipelines 1, 2 and 6", got)
	}
}

func TestCancelOnlyExpiredAttempt(t *testing.T) {
	f := newFake(t)
	f.addPipeline(1, branch, head, "running", "push", "")
	f.addPipeline(2, "main", other, "running", "api", "mq replay "+head)
	f.addPipeline(3, "main", other, "running", "api", "mq replay "+head+"-a2")
	f.addPipeline(4, "main", other, "running", "api", "mq replay "+head+"-a3")
	if err := f.adapter("unit").Cancel(t.Context(), head+"-a2"); err != nil || !slices.Equal(f.writes(), []string{"/pipelines/3/cancel"}) {
		t.Fatalf("Cancel = %v, writes %v", err, f.writes())
	}
}

func TestRedispatchStartsTickOnBaseBranch(t *testing.T) {
	f := newFake(t)
	if err := f.adapter("unit").Redispatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.inputs(); !maps.Equal(got, map[string]string{"MQ_TICK": "tick-queue"}) {
		t.Fatalf("tick variables %v", got)
	}
	f.failOnce = "/pipeline"
	if err := f.adapter("unit").Redispatch(t.Context()); err == nil {
		t.Fatal("failed tick dispatch returned success")
	}
}

// With a tick project, the next tick pipeline is created there and nothing is created in the
// queued project, whose CI configuration a merge request can change.
func TestRedispatchStartsTickInTheTickProject(t *testing.T) {
	f := newFake(t)
	cfg := f.config("unit")
	cfg.TickProject, cfg.TickRef = "group/ticks", "queues"
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Redispatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	ticks, created := slices.Clone(f.ticks), len(f.variables)
	f.mu.Unlock()
	if !slices.Equal(ticks, []string{"queues MQ_TICK=tick-queue"}) || created != 0 {
		t.Fatalf("tick project pipelines %v, queued project pipelines %d", ticks, created)
	}
	for _, bad := range []Config{
		{TickProject: cfg.Project, TickRef: "queues"},
		{TickProject: "ticks", TickRef: "queues"},
		{TickRef: "queues"},
		{TickProject: "group/ticks"},
	} {
		c := f.config("unit")
		c.TickProject, c.TickRef = bad.TickProject, bad.TickRef
		if _, err := New(c); err == nil {
			t.Errorf("New accepted tick project %q, ref %q", bad.TickProject, bad.TickRef)
		}
	}
}
