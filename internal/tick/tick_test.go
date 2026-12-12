package tick

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/core"
	"github.com/millstonehq/mergequeue/internal/store/dir"
)

type fakeForge struct {
	base          string
	batch         *core.Batch
	changes       []core.Change
	basePaths     []string
	merged        []int
	ejected       map[int]string
	refuse, crash int
}

func (f *fakeForge) BaseHead(context.Context) (string, error)       { return f.base, nil }
func (f *fakeForge) Changes(context.Context) ([]core.Change, error) { return f.changes, nil }
func (f *fakeForge) OpenBatch(context.Context) (*core.Batch, error) { return f.batch, nil }

func (f *fakeForge) ChangedPaths(context.Context, string, string) ([]string, error) {
	if f.basePaths != nil {
		return f.basePaths, nil
	}
	return []string{"code.go"}, nil
}
func (f *fakeForge) BuildBatch(_ context.Context, base string, members []core.Member) (*core.Batch, []int, error) {
	f.batch = &core.Batch{Key: core.BatchKey(base, members), Base: base, Members: members, CreatedAt: time.Now()}
	return f.batch, nil, nil
}
func (f *fakeForge) DeleteBatch(context.Context, *core.Batch) error { f.batch = nil; return nil }
func (f *fakeForge) Merge(_ context.Context, id int, _ string) (bool, string, error) {
	if id == f.crash {
		f.crash = 0
		return false, "", errors.New("interrupted publish")
	}
	if id == f.refuse {
		return false, "review required", nil
	}
	f.merged = append(f.merged, id)
	f.base = fmt.Sprintf("new-base-%d", id)
	f.remove(id)
	return true, "", nil
}
func (f *fakeForge) Merged(_ context.Context, id int) (bool, error) {
	return slices.Contains(f.merged, id), nil
}
func (f *fakeForge) Eject(_ context.Context, id int, reason string) error {
	f.ejected[id] = reason
	f.remove(id)
	return nil
}
func (f *fakeForge) FileIssue(context.Context, string, string, []string) error { return nil }
func (f *fakeForge) remove(id int) {
	f.changes = slices.DeleteFunc(f.changes, func(c core.Change) bool { return c.ID == id })
}

type fakeCI struct {
	batch, replay *core.Run
	startedReplay bool
}

func (c *fakeCI) Redispatch(context.Context) error { return nil }

func (c *fakeCI) StartBatch(context.Context, *core.Batch) error            { return nil }
func (c *fakeCI) BatchRun(context.Context, *core.Batch) (*core.Run, error) { return c.batch, nil }
func (c *fakeCI) StartReplay(context.Context, *core.Batch, *core.Run) error {
	c.startedReplay = true
	return nil
}
func (c *fakeCI) ReplayRun(context.Context, *core.Batch, *core.Run) (*core.Run, error) {
	return c.replay, nil
}
func (c *fakeCI) Jobs(context.Context, *core.Run) ([]ci.Job, error)          { return nil, nil }
func (c *fakeCI) RecentBatchDurations(context.Context, int) ([]int64, error) { return nil, nil }

func fixture(t *testing.T) (Queue, *fakeForge, *fakeCI) {
	t.Helper()
	now := time.Now()
	f := &fakeForge{base: "base", ejected: map[int]string{}}
	f.batch = &core.Batch{Key: "test-batch", Base: f.base, CreatedAt: now}
	for id := 1; id <= 3; id++ {
		head := fmt.Sprintf("head-%d", id)
		f.changes = append(f.changes, core.Change{ID: id, Head: head, Ready: true, LabelledAt: now})
		f.batch.Members = append(f.batch.Members, core.Member{ID: id, Head: head})
	}
	c := &fakeCI{batch: &core.Run{ID: "ci", Passed: true, State: core.RunDone, FinishedAt: now}}
	s, err := dir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return Queue{Forge: f, CI: c, Store: s, Config: core.Config{MaxBatch: 3, JobTimeout: time.Hour, StartLimit: time.Hour}}, f, c
}

func runTick(t *testing.T, q Queue) error {
	t.Helper()
	var log bytes.Buffer
	_, err := q.Tick(t.Context(), time.Now(), &log)
	if bytes.Count(log.Bytes(), []byte{'\n'}) != 1 || !json.Valid(log.Bytes()) {
		t.Fatalf("invalid tick log: %s", log.Bytes())
	}
	return err
}

func TestPublish(t *testing.T) {
	for _, tc := range []struct {
		name          string
		refuse, crash int
		want          []int
	}{
		{name: "green", want: []int{1, 2, 3}},
		{name: "refused middle", refuse: 2, want: []int{1}},
		{name: "refused first", refuse: 1},
		{name: "crash after first merge", crash: 2, want: []int{1, 2, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, f, _ := fixture(t)
			key := f.batch.Key
			f.refuse, f.crash = tc.refuse, tc.crash
			if tc.crash != 0 {
				if err := runTick(t, q); err == nil {
					t.Fatal("expected interrupted publish")
				}
				if !slices.Equal(f.merged, []int{1}) || f.batch == nil {
					t.Fatalf("unexpected interrupted state: %+v", f)
				}
			}
			if err := runTick(t, q); err != nil {
				t.Fatal(err)
			}
			if f.batch != nil || !slices.Equal(f.merged, tc.want) {
				t.Fatalf("unexpected publish state: %+v", f)
			}
			d, err := read[decisionRecord](t.Context(), q.Store, decisionKey(key))
			if err != nil || d == nil || d.Outcome != core.OutcomeMerged || len(d.Members) != len(tc.want) {
				t.Fatalf("decision: %+v, %v", d, err)
			}
			if tc.refuse != 0 && (!slices.Equal(d.Ejected, []int{tc.refuse}) || f.ejected[tc.refuse] != "Merge queue: merge refused: review required") {
				t.Fatalf("refusal: %+v, %v", d, f.ejected)
			}
		})
	}
}

func TestRedBatchRequeuesRemainingMembers(t *testing.T) {
	q, f, c := fixture(t)
	c.batch.Passed = false
	key := f.batch.Key
	if err := runTick(t, q); err != nil || !c.startedReplay {
		t.Fatalf("start replay: %v", err)
	}
	c.replay = &core.Run{ID: "replay", State: core.RunDone, Passed: true}
	if err := write(t.Context(), q.Store, "runs/"+key+"/verdict.json", core.Verdict{Kind: core.VerdictCulprit, Culprit: 1}); err != nil {
		t.Fatal(err)
	}
	if err := runTick(t, q); err != nil {
		t.Fatal(err)
	}
	if f.batch != nil || len(f.ejected) != 1 || f.ejected[2] == "" || len(f.merged) != 0 {
		t.Fatalf("unexpected ejection state: %+v", f)
	}
	d, err := read[decisionRecord](t.Context(), q.Store, decisionKey(key))
	if err != nil || d == nil || d.Outcome != core.OutcomeCulprit || !slices.Equal(d.Ejected, []int{2}) {
		t.Fatalf("decision: %+v, %v", d, err)
	}
	if err := runTick(t, q); err != nil {
		t.Fatal(err)
	}
	if f.batch == nil || f.batch.Key == key || len(f.batch.Members) != 2 || f.batch.Members[0].ID != 1 || f.batch.Members[1].ID != 3 {
		t.Fatalf("unexpected next batch: %+v", f.batch)
	}
}

func TestBaseDriftPathsMatchNestedFiles(t *testing.T) {
	for _, paths := range [][]string{
		{"pins/service.yaml", "pins/deep/nested/service.yaml"},
		{"pins/service.yaml", "src/code.go"},
	} {
		q, f, _ := fixture(t)
		f.base = "new-base"
		f.basePaths = paths
		q.BaseDriftPaths = []string{"pins/**/*.yaml"}
		s, _, _, err := q.observe(t.Context(), time.Now())
		want := paths[1] != "src/code.go"
		if err != nil || s.BaseDrift != want {
			t.Fatalf("base drift for %v = %t, %v, want %t", paths, s.BaseDrift, err, want)
		}
	}
}

func TestFlakeTitle(t *testing.T) {
	const prefix = "Merge queue: flaky test "
	if got := flakeTitle("test::example"); got != prefix+"test::example" {
		t.Fatalf("title = %q", got)
	}
	id := strings.Repeat("界", 250)
	if got := flakeTitle(id); got != prefix+strings.Repeat("界", 199-len(prefix)) {
		t.Fatalf("truncated title is %d characters and valid UTF-8 = %t", utf8.RuneCountInString(got), utf8.ValidString(got))
	}
}
