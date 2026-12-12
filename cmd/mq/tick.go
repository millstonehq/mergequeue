package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"time"

	"github.com/millstonehq/mergequeue/internal/config"
	"github.com/millstonehq/mergequeue/internal/core"
	"github.com/millstonehq/mergequeue/internal/tick"
)

func runTicks(ctx context.Context, args []string, stdout io.Writer, q tick.Queue, cfg config.Config, now func() time.Time, sleep func(context.Context, time.Duration) error) error {
	started := now()
	flags := flag.NewFlagSet("tick", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	loop := flags.Bool("loop", false, "tick until the queue is idle or held")
	timeout := flags.Duration("job-timeout", cfg.Core.JobTimeout, "tick workflow job timeout")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("usage: mq tick [--loop [--job-timeout duration]]")
	}
	if *loop && cfg.CI.Tick == "" {
		return errors.New("ci.tick is required for mq tick --loop")
	}
	if *timeout <= 0 {
		return errors.New("--job-timeout must be a positive duration")
	}

	handoff := started.Add(*timeout - 2*time.Minute)
	for {
		tickCtx, cancel := context.WithTimeout(ctx, 55*time.Second)
		action, err := q.Tick(tickCtx, now().UTC(), stdout)
		cancel()
		if err != nil || !*loop || action.Kind == core.ActWait && (action.Reason == "idle" || action.Reason == "base fails") {
			return err
		}
		remaining := handoff.Sub(now())
		if remaining > 0 {
			if err := sleep(ctx, min(time.Minute, remaining)); err != nil {
				return err
			}
			if now().Before(handoff) {
				continue
			}
		}
		dispatchCtx, cancel := context.WithTimeout(ctx, 55*time.Second)
		defer cancel()
		return q.CI.Redispatch(dispatchCtx)
	}
}

func sleepContext(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
