package main

import (
	"context"
	"errors"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/tick"
)

type script struct {
	results []tick.Result
	errs    []error
	calls   int
}

func (s *script) Tick(context.Context, time.Time) (tick.Result, error) {
	i := min(s.calls, len(s.results)-1)
	s.calls++
	return s.results[i], s.errs[i]
}

func loopWith(t *testing.T, s *script, timeout string) (calls int, dispatched bool, err error) {
	t.Helper()
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	err = runTicks(context.Background(), []string{"--loop", "--job-timeout", timeout}, io.Discard, s,
		func(context.Context) error { dispatched = true; return nil },
		func() time.Time { return clock },
		func(_ context.Context, d time.Duration) error { clock = clock.Add(d); return nil })
	return s.calls, dispatched, err
}

func TestLoopKeepsGoingThroughErrors(t *testing.T) {
	boom := errors.New("GitHub 502")
	s := &script{
		results: []tick.Result{{}, {}, {Phase: "testing"}, {Idle: true}},
		errs:    []error{boom, boom, nil, nil},
	}
	calls, dispatched, err := loopWith(t, s, "12m")
	if err != nil || calls != 4 || dispatched {
		t.Fatalf("calls %d dispatched %v err %v", calls, dispatched, err)
	}
}

func TestLoopHandsOffBeforeTheJobTimeout(t *testing.T) {
	s := &script{results: []tick.Result{{Phase: "testing"}}, errs: []error{errors.New("down")}}
	calls, dispatched, err := loopWith(t, s, "12m")
	if err != nil || !dispatched || calls < 9 || calls > 10 {
		t.Fatalf("calls %d dispatched %v err %v", calls, dispatched, err)
	}
}

func TestHandoffCountsFromTheJobStart(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 4, 0, 0, time.UTC)
	started := now.Add(-4 * time.Minute)
	if got, want := handoffDeadline(now, started.Unix(), 12*time.Minute), now.Add(6*time.Minute); !got.Equal(want) {
		t.Fatalf("handoff %v, want %v", got, want)
	}
	clock := now
	var dispatchedAt time.Time
	s := &script{results: []tick.Result{{Phase: "testing"}}, errs: []error{nil}}
	err := runTicks(context.Background(),
		[]string{"--loop", "--job-timeout", "12m", "--job-started", strconv.FormatInt(started.Unix(), 10)}, io.Discard, s,
		func(context.Context) error { dispatchedAt = clock; return nil },
		func() time.Time { return clock },
		func(_ context.Context, d time.Duration) error { clock = clock.Add(d); return nil })
	if err != nil || !dispatchedAt.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("dispatched at %v err %v", dispatchedAt, err)
	}
}
