//go:build unix

// Package supervise keeps a process group running: it restarts it when the
// app's files change, restarts it after a crash with backoff, and stops it
// when its context ends.
package supervise

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/procgroup"
	"github.com/stubbedev/laraveld/internal/watch"
)

// HealthyUptime is how long a process must have run for its exit not to
// count as a crash.
const HealthyUptime = 15 * time.Second

const (
	maxCrashes       = 5
	stderrLines      = 20
	maxReportedPaths = 5
)

//nolint:gochecknoglobals // a constant cause; Go has no struct constants
var requestCause = startCause{kind: Restarted, reason: ReasonRequest, paths: nil}

// ErrGaveUp is returned by Run when a process without watching crashed too
// often in a row.
var ErrGaveUp = errors.New("supervise: gave up")

var (
	errNoStart       = errors.New("supervise: no Start function")
	errChangesClosed = errors.New("supervise: change stream closed")
	errUnknownAction = errors.New("supervise: unknown OnChange action")
)

// Action is what OnChange asks of the supervisor for a running process.
type Action int

const (
	// Ignore keeps the process running as it is.
	Ignore Action = iota
	// Restart stops the process group and starts it again.
	Restart
)

// Process describes what Run keeps running.
type Process struct {
	// Name identifies the process in events.
	Name string
	// Start starts the process group with its stderr connected to the given
	// writer, which tees into Stderr and the recent lines gave_up reports.
	Start func(ctx context.Context, stderr io.Writer) (*procgroup.Group, error)
	// Stderr receives the child's stderr; nil discards it.
	Stderr io.Writer
	// Changes delivers batches of changed files; nil disables watching.
	Changes <-chan watch.Batch
	// OnChange decides what a batch means for the running group; nil
	// restarts it. It is not asked while no process runs: then any batch
	// starts it.
	OnChange func(ctx context.Context, b watch.Batch, g *procgroup.Group) Action
	// Restarts delivers requests to restart the process, crashed or not: each
	// is a channel closed once the process has started again, or once Run
	// returns. nil disables them.
	Restarts <-chan chan<- struct{}
	// Grace is how long a stop waits after SIGTERM before SIGKILL.
	Grace time.Duration
	// Events receives every lifecycle event; nil drops them.
	Events func(Event)
}

// Run starts p and keeps it running until ctx ends, then stops its group and
// returns nil. It returns an error when Start fails, when the change stream
// reports a watch error, or, without watching, wrapping ErrGaveUp once the
// process crashed too often in a row. The group is stopped before Run returns
// in every case.
func Run(ctx context.Context, p Process) error {
	return supervised(ctx, p, clock.System{})
}

type state func(ctx context.Context) state

type batchHandler func(ctx context.Context, b watch.Batch) state

type startCause struct {
	kind   Kind
	reason Reason
	paths  []string
}

type supervisor struct {
	p         Process
	clock     clock.Clock
	lines     *ring
	tee       io.Writer
	group     *procgroup.Group
	startedAt time.Time
	crashes   int
	err       error
	// requested are the restart requests to answer once the process has
	// started again.
	requested []chan<- struct{}
}

func supervised(ctx context.Context, proc Process, clk clock.Clock) error {
	if proc.Start == nil {
		return fmt.Errorf("%w for %q", errNoStart, proc.Name)
	}

	lines := newRing(stderrLines)

	tee := io.Writer(lines)
	if proc.Stderr != nil {
		tee = io.MultiWriter(lines, proc.Stderr)
	}

	sup := &supervisor{
		p:         proc,
		clock:     clk,
		lines:     lines,
		tee:       tee,
		group:     nil,
		startedAt: time.Time{},
		crashes:   0,
		err:       nil,
		requested: nil,
	}

	for next := sup.starting(startCause{kind: Started, reason: "", paths: nil}); next != nil; {
		next = next(ctx)
	}

	return errors.Join(sup.err, sup.shutdown(ctx))
}

func (s *supervisor) starting(cause startCause) state {
	return func(ctx context.Context) state {
		if ctx.Err() != nil {
			return nil
		}

		s.lines.Reset()

		group, err := s.p.Start(ctx, s.tee)
		if err != nil {
			return s.fail(fmt.Errorf("supervise: start %q: %w", s.p.Name, err))
		}

		s.group = group
		s.startedAt = s.clock.Now()

		started := s.event(cause.kind)
		started.PID = group.PID()
		started.Reason = cause.reason
		started.Paths = cause.paths
		s.emit(started)
		s.answerRequests()

		return s.running
	}
}

func (s *supervisor) running(ctx context.Context) state {
	select {
	case <-ctx.Done():
		return nil
	case <-s.group.Done():
		return s.exited
	case b, ok := <-s.p.Changes:
		return s.received(ctx, b, ok, s.decide)
	case done := <-s.p.Restarts:
		s.requested = append(s.requested, done)

		return s.stopping(s.starting(requestCause))
	}
}

func (s *supervisor) decide(ctx context.Context, batch watch.Batch) state {
	action := Restart
	if s.p.OnChange != nil {
		action = s.p.OnChange(ctx, batch, s.group)
	}

	switch action {
	case Ignore:
		return s.running
	case Restart:
		return s.stopping(s.starting(changeCause(batch)))
	default:
		return s.fail(fmt.Errorf("%w %d from %q", errUnknownAction, action, s.p.Name))
	}
}

func (s *supervisor) stopping(next state) state {
	return func(ctx context.Context) state {
		err := s.stopGroup(ctx)
		if err != nil {
			return s.fail(err)
		}

		return next
	}
}

func (s *supervisor) exited(ctx context.Context) state {
	exit := ExitOf(s.group, s.clock.Now().Sub(s.startedAt))

	exitedEvent := s.event(Exited)
	exitedEvent.PID = s.group.PID()
	exitedEvent.Exit = exit
	s.emit(exitedEvent)

	err := s.stopGroup(ctx)
	if err != nil {
		return s.fail(err)
	}

	if time.Duration(exit.Uptime) >= HealthyUptime {
		s.crashes = 0

		return s.starting(startCause{kind: Restarted, reason: ReasonExit, paths: nil})
	}

	s.crashes++

	if s.crashes >= maxCrashes {
		return s.gaveUp(exitedEvent)
	}

	delay := clock.Backoff(s.crashes)

	backoffEvent := s.event(Backoff)
	backoffEvent.Delay = Millis(delay)
	backoffEvent.Crashes = s.crashes
	s.emit(backoffEvent)

	return s.backoff(delay)
}

func (s *supervisor) gaveUp(exited Event) state {
	gaveUp := s.event(GaveUp)
	gaveUp.PID = exited.PID
	gaveUp.Exit = exited.Exit
	gaveUp.Crashes = s.crashes
	gaveUp.Stderr = s.lines.Lines()
	s.emit(gaveUp)

	if s.p.Changes == nil {
		return s.fail(fmt.Errorf(
			"%w on %q after %d crashes in a row, last exit code %d", ErrGaveUp, s.p.Name, s.crashes, exited.Code,
		))
	}

	return s.waiting
}

func (s *supervisor) backoff(delay time.Duration) state {
	return func(ctx context.Context) state {
		fire, stop := s.clock.Timer(delay)
		defer func() { _ = stop() }()

		select {
		case <-ctx.Done():
			return nil
		case <-fire:
			return s.starting(startCause{kind: Restarted, reason: ReasonRetry, paths: nil})
		case b, ok := <-s.p.Changes:
			return s.received(ctx, b, ok, s.restartIdle)
		case done := <-s.p.Restarts:
			return s.restartRequested(done)
		}
	}
}

func (s *supervisor) waiting(ctx context.Context) state {
	select {
	case <-ctx.Done():
		return nil
	case b, ok := <-s.p.Changes:
		return s.received(ctx, b, ok, s.restartIdle)
	case done := <-s.p.Restarts:
		return s.restartRequested(done)
	}
}

func (s *supervisor) restartRequested(done chan<- struct{}) state {
	s.crashes = 0
	s.requested = append(s.requested, done)

	return s.starting(requestCause)
}

func (s *supervisor) answerRequests() {
	for _, done := range s.requested {
		close(done)
	}

	s.requested = nil
}

func (s *supervisor) restartIdle(_ context.Context, b watch.Batch) state {
	s.crashes = 0

	return s.starting(changeCause(b))
}

func (s *supervisor) received(ctx context.Context, batch watch.Batch, ok bool, handle batchHandler) state {
	switch {
	case !ok && ctx.Err() != nil:
		return nil
	case !ok:
		return s.fail(fmt.Errorf("%w while supervising %q", errChangesClosed, s.p.Name))
	case batch.Err != nil:
		return s.fail(fmt.Errorf("supervise: watching for %q: %w", s.p.Name, batch.Err))
	default:
		return handle(ctx, batch)
	}
}

func (s *supervisor) fail(err error) state {
	s.err = err

	return nil
}

func (s *supervisor) stopGroup(ctx context.Context) error {
	group := s.group
	s.group = nil

	err := group.Stop(context.WithoutCancel(ctx), s.p.Grace)
	if err != nil {
		return fmt.Errorf("supervise: stop %q (pid %d): %w", s.p.Name, group.PID(), err)
	}

	return nil
}

func (s *supervisor) shutdown(ctx context.Context) error {
	stopped := s.event(Stopped)

	var err error

	if s.group != nil {
		stopped.PID = s.group.PID()
		err = s.stopGroup(ctx)
	}

	s.emit(stopped)
	s.answerRequests()

	return err
}

func (s *supervisor) event(kind Kind) Event {
	return Event{
		Exit:    nil,
		At:      s.clock.Now().UTC(),
		Kind:    kind,
		Name:    s.p.Name,
		PID:     0,
		Reason:  "",
		Paths:   nil,
		Delay:   0,
		Crashes: 0,
		Stderr:  nil,
	}
}

func (s *supervisor) emit(event Event) {
	if s.p.Events != nil {
		s.p.Events(event)
	}
}

func changeCause(b watch.Batch) startCause {
	return startCause{
		kind:   Restarted,
		reason: ReasonChange,
		paths:  slices.Clone(b.Paths[:min(len(b.Paths), maxReportedPaths)]),
	}
}
