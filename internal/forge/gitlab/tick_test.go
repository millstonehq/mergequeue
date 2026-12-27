package gitlab

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/ci/gitlabci"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
	"github.com/millstonehq/mergequeue/internal/tick"
)

var start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// The fake project has two approved merge requests. Their head pipelines pass.
// The list excludes merge requests the tick closed or removed from the queue.
func tickProject(t *testing.T) *server {
	s := newServer(t)
	h := s.fake
	for _, id := range []int{1, 2} {
		path := mrPath(id)
		p := object{"id": id, "sha": heads[id], "ref": fmt.Sprintf("refs/merge-requests/%d/head", id)}
		h.set("GET "+path, readyMR(field("iid", id), field("author", object{"id": 10, "name": "a", "username": "author"}), field("sha", heads[id]), field("head_pipeline", p)))
		h.set("GET "+path+"/resource_label_events", list{object{
			"action": "add", "created_at": start.Add(time.Duration(id-3) * time.Minute), "label": object{"name": "queue"},
		}})
		h.set("GET "+path+"/approvals", approvals(true, nil, 11))
		h.set("GET "+path+"/reviewers", list{})
		h.set("GET "+path+"/discussions", list{})
		h.set("GET "+path+"/notes", list{})
		h.set("POST "+path+"/notes", object{})
		h.set("PUT "+path, object{})
		h.set("POST /statuses/"+heads[id], object{})
		h.set("GET /pipelines/"+strconv.Itoa(id)+"/jobs", list{object{"name": "lint", "status": "success"}})
		h.set("GET /pipelines/"+strconv.Itoa(id)+"/bridges", list{})
	}
	h.set("GET /merge_requests", func() any {
		mrs := list{}
		for _, id := range []int{1, 2} {
			update := h.bodies["PUT "+mrPath(id)]
			if !removedQueueLabel(update) && update["state_event"] != "close" {
				mrs = append(mrs, object{"iid": id, "sha": heads[id]})
			}
		}
		return mrs
	})
	h.set("GET /issues", list{})
	h.set("POST /issues", object{"id": 4})
	return s
}

// Intercept the calls that read or advance the queue. All reads and writes go
// through the two adapters, including a retry in an empty clone after a crash.
type tickClient struct {
	*Forge
	ci.CI
	project                *server
	barrier                *sync.WaitGroup
	calls, crashAt, builds int
	cancel                 context.CancelFunc
	passed                 string
}

func (s *server) client() *tickClient {
	c, err := gitlabci.New(gitlabci.Config{BaseURL: s.fake.URL, Project: "group/app", BaseBranch: "main",
		Required: []string{"test"}, Token: testToken, TickMarker: "1"})
	if err != nil {
		s.t.Fatal(err)
	}
	return &tickClient{Forge: s.forge(), CI: c, project: s}
}

func (c *tickClient) queue() tick.Queue {
	return tick.Queue{Forge: c, CI: c, Method: forge.Squash, Log: io.Discard, Version: "test",
		Config: machine.Config{MaxBatch: 2, StartLimit: 5 * time.Minute, BatchTimeout: 30 * time.Minute,
			ReplayLimit: 30 * time.Minute, PublishLimit: 5 * time.Minute},
		OrderReplayJobs: func(_ context.Context, failed []ci.Job) ([]ci.Job, error) {
			return failed, nil
		},
		ReadSlots: func(context.Context, string) ([]machine.JobResults, error) {
			return []machine.JobResults{{Tests: []string{"t"}, Slots: []map[string]machine.TestResult{{"t": machine.Pass}, {"t": machine.Pass}, {"t": machine.Fail}}}}, nil
		},
	}
}

func (c *tickClient) step() {
	c.calls++
	if c.calls == c.crashAt {
		c.cancel()
	}
}

func (c *tickClient) ReadRecord(ctx context.Context) ([]byte, string, error) {
	c.step()
	data, commit, err := c.Forge.ReadRecord(ctx)
	if c.barrier != nil {
		c.barrier.Done()
		c.barrier.Wait()
	}
	return data, commit, err
}

func (c *tickClient) Main(ctx context.Context) (string, error) {
	c.step()
	return c.Forge.Main(ctx)
}

func (c *tickClient) Changes(ctx context.Context) ([]forge.Change, error) {
	c.step()
	return c.Forge.Changes(ctx)
}

func (c *tickClient) WriteRecord(ctx context.Context, data []byte, prev, message string) (string, error) {
	c.step()
	return c.Forge.WriteRecord(ctx, data, prev, message)
}

func (c *tickClient) BuildBatch(ctx context.Context, key, base string, ms []machine.Member, method forge.MergeMethod) (machine.Build, error) {
	c.step()
	c.builds++
	b, err := c.Forge.BuildBatch(ctx, key, base, ms, method)
	if err != nil || b.Head == "" {
		return b, err
	}
	// A push starts CI. Only the batch containing the first change alone passes.
	status := "failed"
	if slices.Equal(ms, members(1)) {
		status = "success"
	}
	h := c.project.fake
	batch := object{"id": 3, "ref": machine.BatchBranch(key), "sha": b.Head, "status": status, "source": "push"}
	replay := object{"id": 4, "ref": "main", "name": "mq replay " + b.Head, "status": "success", "source": "api"}
	h.set("GET /pipelines/3/jobs", list{object{"id": 5, "name": "test", "status": status}})
	h.set("POST /pipeline", replay)
	h.set("GET /pipelines", func() any {
		if status == "failed" && slices.Contains(h.calls, "POST /pipeline") {
			return list{batch, replay}
		}
		return list{batch}
	})
	return b, nil
}

func (c *tickClient) Runs(ctx context.Context, head string) (ci.Runs, error) {
	c.step()
	r, err := c.CI.Runs(ctx, head)
	if err == nil && r.State == machine.RunPassed {
		c.passed = head
	}
	return r, err
}

func (c *tickClient) StartReplay(ctx context.Context, key, head string, commits []string, failed []ci.Job) error {
	c.step()
	return c.CI.StartReplay(ctx, key, head, commits, failed)
}

func (c *tickClient) Replay(ctx context.Context, key, head string) (ci.Replay, error) {
	c.step()
	return c.CI.Replay(ctx, key, head)
}

func (c *tickClient) FastForward(ctx context.Context, base, head string) error {
	c.step()
	if head != c.passed {
		c.project.t.Errorf("publishing %s, only %s passed", head, c.passed)
	}
	return c.Forge.FastForward(ctx, base, head)
}

func TestBatchPipelineFailedWithoutJobs(t *testing.T) {
	s := tickProject(t)
	q := s.client().queue()
	if res, err := q.Tick(t.Context(), start); err != nil || res.Phase != machine.Testing {
		t.Fatalf("build: %+v, %v", res, err)
	}
	s.fake.set("GET /pipelines/3/jobs", list{})
	if res, err := q.Tick(t.Context(), start.Add(time.Minute)); err != nil || res.Phase != machine.Idle {
		t.Fatalf("failed pipeline: %+v, %v", res, err)
	}
	if res, err := s.client().queue().Tick(t.Context(), start.Add(2*time.Minute)); err != nil || !res.Idle {
		t.Fatalf("next tick: %+v, %v", res, err)
	}
	if s.fake.count("POST /pipeline") != 0 || s.git("rev-parse", "main") != baseSHA {
		t.Fatal("empty failure dispatched a replay or moved main")
	}
}

func TestConcurrentTicks(t *testing.T) {
	s := tickProject(t)
	var bothRead sync.WaitGroup
	bothRead.Add(2)
	var wg sync.WaitGroup
	clients := []*tickClient{s.client(), s.client()}
	for _, c := range clients {
		c.barrier = &bothRead
		wg.Go(func() {
			res, err := c.queue().Tick(t.Context(), start)
			if err != nil {
				t.Errorf("tick: %v", err)
			}
			lost := strings.Contains(res.Reason, "another tick") && c.builds == 0
			won := res.Phase == machine.Testing && c.builds == 1
			if !won && !lost {
				t.Errorf("tick %+v, builds %d", res, c.builds)
			}
		})
	}
	wg.Wait()
	a, b := clients[0], clients[1]
	if a.builds+b.builds != 1 || s.git("rev-parse", "main") != baseSHA {
		t.Fatalf("builds %d + %d, pushes %v", a.builds, b.builds, s.pushlog())
	}
}

// Run the culprit-then-merge path once to enumerate its calls, then interrupt
// each call in turn. Recovery must publish exactly the tested first change.
func TestCrashAtEveryPoint(t *testing.T) {
	run := func(t *testing.T, at int) int {
		s := tickProject(t)
		c := s.client()
		c.crashAt = at
		var log bytes.Buffer
		q := c.queue()
		q.Log = &log
		crashed := false
		for i := range 40 {
			ctx, cancel := context.WithCancel(t.Context())
			c.cancel = cancel
			res, err := q.Tick(ctx, start.Add(time.Duration(i)*time.Minute))
			interrupted := ctx.Err() != nil
			cancel()
			if interrupted {
				crashed = true
				fresh := s.client()
				c.Forge, c.CI = fresh.Forge, fresh.CI
				continue
			}
			if err != nil {
				t.Fatalf("tick %d: %v\n%s", i, err, &log)
			}
			if !res.Idle {
				continue
			}
			if (at > 0) != crashed || c.passed == "" || s.git("rev-parse", "main") != c.passed ||
				s.git("diff", "--name-only", baseSHA, "main") != "one.txt" || s.fake.count("POST /pipeline") != 1 ||
				!removedQueueLabel(s.fake.bodies["PUT /merge_requests/2"]) {
				t.Fatalf("crashed %t, passed %s, pushes %v\n%s", crashed, c.passed, s.pushlog(), &log)
			}
			return c.calls
		}
		t.Fatalf("queue did not drain\n%s", &log)
		return 0
	}
	points := run(t, 0)
	if points < 20 {
		t.Fatalf("only %d crash points covered", points)
	}
	for at := 1; at <= points; at++ {
		t.Run(strconv.Itoa(at), func(t *testing.T) {
			t.Parallel()
			run(t, at)
		})
	}
}
