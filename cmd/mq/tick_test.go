package main

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/config"
	"github.com/millstonehq/mergequeue/internal/core"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/store"
	"github.com/millstonehq/mergequeue/internal/store/dir"
	"github.com/millstonehq/mergequeue/internal/tick"
)

type loopForge struct {
	forge.Forge
	batch *core.Batch
	err   error
	ticks int
}

func (f *loopForge) BaseHead(context.Context) (string, error) {
	f.ticks++
	return "base", f.err
}

func (f *loopForge) Changes(context.Context) ([]core.Change, error) { return nil, nil }

func (f *loopForge) OpenBatch(context.Context) (*core.Batch, error) { return f.batch, nil }

type loopCI struct {
	ci.CI
	dispatches int
}

func (c *loopCI) BatchRun(context.Context, *core.Batch) (*core.Run, error) {
	return &core.Run{State: core.RunRunning}, nil
}

func (c *loopCI) ReplayRun(context.Context, *core.Batch, *core.Run) (*core.Run, error) {
	return nil, nil
}

func (c *loopCI) RecentBatchDurations(context.Context, int) ([]int64, error) { return nil, nil }

func (c *loopCI) Redispatch(context.Context) error {
	c.dispatches++
	return nil
}

func TestTickLoop(t *testing.T) {
	tickError := errors.New("forge unavailable")
	for _, tc := range []struct {
		name                  string
		busy, held            bool
		timeout               string
		forgeErr              error
		wantTicks, dispatches int
		wantSleeps            []time.Duration
	}{
		{name: "idle", wantTicks: 1},
		{name: "base fails", held: true, wantTicks: 1},
		{name: "config deadline", busy: true, wantTicks: 2, dispatches: 1, wantSleeps: []time.Duration{time.Minute, 30 * time.Second}},
		{name: "override deadline", busy: true, timeout: "2m", wantTicks: 1, dispatches: 1},
		{name: "tick error takes priority", timeout: "2m", forgeErr: tickError, wantTicks: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := dir.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx := t.Context()
			now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
			f := &loopForge{err: tc.forgeErr}
			if tc.busy {
				f.batch = &core.Batch{Key: "batch", Base: "base", CreatedAt: now}
			}
			if tc.held {
				if err := s.Put(ctx, store.BaseFailsPrefix+"base.json", []byte("{}")); err != nil {
					t.Fatal(err)
				}
			}
			c := &loopCI{}
			var cfg config.Config
			cfg.Core.JobTimeout = 3*time.Minute + 30*time.Second
			cfg.Core.StartLimit = 5 * time.Minute
			cfg.CI.Tick = "tick.yml"
			q := tick.Queue{Forge: f, CI: c, Store: s, Config: cfg.Core}
			args := []string{"--loop"}
			if tc.timeout != "" {
				args = append(args, "--job-timeout", tc.timeout)
			}
			var slept []time.Duration
			sleep := func(_ context.Context, duration time.Duration) error {
				slept = append(slept, duration)
				now = now.Add(duration)
				return nil
			}
			var output bytes.Buffer
			err = runTicks(ctx, args, &output, q, cfg, func() time.Time { return now }, sleep)
			if !errors.Is(err, tc.forgeErr) {
				t.Fatalf("tick error = %v, want %v", err, tc.forgeErr)
			}
			if f.ticks != tc.wantTicks || c.dispatches != tc.dispatches || !slices.Equal(slept, tc.wantSleeps) {
				t.Fatalf("ticks = %d, dispatches = %d, sleeps = %v; want %d, %d, %v; log: %s",
					f.ticks, c.dispatches, slept, tc.wantTicks, tc.dispatches, tc.wantSleeps, &output)
			}
		})
	}
}
