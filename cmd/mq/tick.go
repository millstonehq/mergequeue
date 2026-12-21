package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/millstonehq/mergequeue/internal/tick"
)

// ticker is implemented by tick.Queue; tests replace it with a script.
type ticker interface {
	Tick(ctx context.Context, now time.Time) (tick.Result, error)
}

// runTicks runs one tick, or with --loop ticks once a minute until the queue is idle. An error never ends the loop while a batch is open: it is logged and the next
// minute retries, and the phase deadlines bound how long a phase can wait. Two minutes
// before the job timeout the loop dispatches the tick workflow again and exits.
func runTicks(ctx context.Context, args []string, stderr io.Writer, q ticker, redispatch func(context.Context) error,
	now func() time.Time, sleep func(context.Context, time.Duration) error) error {
	flags := flag.NewFlagSet("tick", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	loop := flags.Bool("loop", false, "tick until the queue is idle")
	timeout := flags.Duration("job-timeout", 12*time.Minute, "the tick workflow's job timeout")
	started := flags.Int64("job-started", 0, "unix seconds when the tick job started; default: when mq started")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || *timeout <= 2*time.Minute {
		return errors.New("usage: mq tick [--loop [--job-timeout duration > 2m] [--job-started unix-seconds]]")
	}
	handoff := handoffDeadline(now(), *started, *timeout)
	for {
		tickCtx, cancel := context.WithTimeout(ctx, 50*time.Second)
		res, err := q.Tick(tickCtx, now().UTC())
		cancel()
		if !*loop {
			return err
		}
		if err != nil {
			fmt.Fprintf(stderr, "tick failed, retrying in a minute: %v\n", err)
		}
		if err == nil && res.Idle {
			return nil
		}
		if !now().Add(time.Minute).Before(handoff) {
			dispatchCtx, cancel := context.WithTimeout(ctx, 50*time.Second)
			defer cancel()
			return redispatch(dispatchCtx)
		}
		if err := sleep(ctx, time.Minute); err != nil {
			return err
		}
	}
}

// handoffDeadline is two minutes before the job timeout, counted from the job's start when
// --job-started gives it, so the steps before mq (checkout, install) count toward the timeout.
func handoffDeadline(now time.Time, jobStarted int64, timeout time.Duration) time.Time {
	start := now
	if jobStarted > 0 {
		start = time.Unix(jobStarted, 0)
	}
	return start.Add(timeout - 2*time.Minute)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
