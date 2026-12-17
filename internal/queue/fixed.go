//go:build unix

package queue

import (
	"context"
	"time"

	"github.com/stubbedev/laraveld/internal/queue/scaling"
)

// Fixed owns the workers of one group on a connection laraveld cannot read
// the backlog of: it keeps Group.Fixed workers running, replaces those that
// exit or drain, and waits out a crash pause. It is not safe for concurrent
// use; Run drives it from one goroutine.
type Fixed struct {
	pool
}

// NewFixed returns the fixed workers of group, started as workers says.
func NewFixed(group Group, workers Workers, deps Deps) *Fixed {
	return &Fixed{pool: newPool(group, workers, deps)}
}

// Run keeps the group's workers running and drains them on every drain
// request until ctx is done or starting or signalling a worker fails. It
// leaves the workers running; Shutdown stops them.
func (f *Fixed) Run(ctx context.Context, drains <-chan struct{}) error {
	for {
		err := f.fill()
		if err != nil {
			return err
		}

		resumed, stop := f.resumeTimer()

		select {
		case <-ctx.Done():
			stop()

			return nil
		case <-drains:
			err = f.drainAll()
		case <-f.exited:
			f.reap()
		case <-resumed:
		}

		stop()

		if err != nil {
			return err
		}
	}
}

// Shutdown sends SIGTERM to every worker not draining yet, waits up to grace
// for all of them or until ctx ends, then kills what is left.
func (f *Fixed) Shutdown(ctx context.Context, grace time.Duration) error {
	defer f.report()

	return f.shutdown(ctx, grace)
}

// fill starts workers until Group.Fixed of them are not draining, unless the
// group is paused, and reports the group's status.
func (f *Fixed) fill() error {
	defer f.report()

	serving := 0

	for _, w := range f.live {
		if !w.draining {
			serving++
		}
	}

	return f.startWorkers(f.group.Fixed()-serving, nil)
}

// resumeTimer fires when the crash pause ends; it never fires while the
// group is not paused.
func (f *Fixed) resumeTimer() (<-chan time.Time, func() bool) {
	if !f.paused() {
		return nil, func() bool { return false }
	}

	return f.deps.Clock.Timer(f.pausedUntil.Sub(f.deps.Clock.Now()))
}

func (f *Fixed) report() {
	f.publish(f.status(scaling.Fixed, nil))
}
