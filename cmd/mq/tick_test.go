package main

import (
	"context"
	"errors"
	"io"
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

func TestLoopExitsWhenStopped(t *testing.T) {
	s := &script{results: []tick.Result{{Stopped: true, Reason: "newer record"}}, errs: []error{nil}}
	if _, dispatched, err := loopWith(t, s, "12m"); err == nil || dispatched {
		t.Fatalf("dispatched %v err %v", dispatched, err)
	}
}
