//go:build unix

package queue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/queue/scaling"
	"github.com/stubbedev/laraveld/internal/supervise"
)

const (
	// crashLimit is how many crashes in a row pause a group.
	crashLimit = 3
	// crashPause is how long a paused group starts no worker.
	crashPause = 30 * time.Second
)

var errInvalidGroup = errors.New("invalid queue group")

// Group is one autoscaled set of workers sharing a list of queues, with every
// setting checked and in the unit queue:work takes.
type Group struct {
	name          string
	queues        []string
	min           int
	max           int
	jobsPerWorker int
	poll          time.Duration
	cooldown      int
	memory        int
	timeout       devconfig.Seconds
	tries         int
	sleep         devconfig.Seconds
	maxTime       devconfig.Seconds
	verbose       bool
	ignored       []string
}

// NewGroup checks cfg with devconfig.Group.Validate and resolves its
// defaults against conn: the connection's own queue when cfg names none, and
// the driver's --max-time when cfg sets none. On a connection with fixed
// workers, the autoscaling settings cfg sets are Ignored.
func NewGroup(name string, cfg devconfig.Group, conn Connection) (Group, error) {
	err := cfg.Validate()
	if err != nil {
		return Group{}, fmt.Errorf("%w %q: %w", errInvalidGroup, name, err)
	}

	group := Group{
		name:          name,
		queues:        cfg.Queues,
		min:           cfg.Min,
		max:           cfg.Max,
		jobsPerWorker: cfg.JobsPerWorker,
		poll:          time.Duration(cfg.Poll),
		cooldown:      cfg.Cooldown,
		memory:        cfg.Memory,
		timeout:       cfg.Timeout,
		tries:         cfg.Tries,
		sleep:         cfg.Sleep,
		maxTime:       conn.spec.defaultMaxTime,
		verbose:       cfg.Verbose,
		ignored:       nil,
	}

	if conn.spec.scaling() == scaling.Fixed {
		group.ignored = devconfig.AutoscalingSettingsSet(cfg)
	}

	if len(group.queues) == 0 {
		group.queues = []string{conn.queue}
	}

	if cfg.MaxTime != nil {
		group.maxTime = *cfg.MaxTime
	}

	return group, nil
}

// Name is the group's name.
func (g Group) Name() string { return g.name }

// Queues is the group's queues, in priority order.
func (g Group) Queues() []string { return g.queues }

// Poll is how often the group wants its backlog read.
func (g Group) Poll() time.Duration { return g.poll }

// Ignored is the keys of the settings the group sets that have no effect on
// its connection: the autoscaling ones, when its workers are fixed.
func (g Group) Ignored() []string { return g.ignored }

// Fixed is how many workers the group runs when they are fixed: its min, at
// least one.
func (g Group) Fixed() int { return max(g.min, 1) }

// QueuesOf is every queue of groups once, in the order the groups list them.
func QueuesOf(groups []Group) []string {
	var queues []string

	for _, group := range groups {
		for _, name := range group.queues {
			if !slices.Contains(queues, name) {
				queues = append(queues, name)
			}
		}
	}

	return queues
}

// Totals is a group's backlog summed over its queues.
type Totals struct {
	Pending  int64
	Reserved int64
	Delayed  int64
}

// TotalsOf sums depths.
func TotalsOf(depths []Depth) Totals {
	var totals Totals

	for _, depth := range depths {
		totals.Pending += depth.Pending
		totals.Reserved += depth.Reserved
		totals.Delayed += depth.Delayed
	}

	return totals
}

// Target is how many workers group should have for backlog while live workers
// run: one per jobs_per_worker pending jobs, never fewer than the jobs in
// flight that live workers hold, clamped to [min, max]. Jobs in flight alone
// never add a worker: a job reserved by a dead worker stays reserved until
// retry_after, and a new worker could not take it.
func Target(backlog Totals, live int, group Group) int {
	perWorker := int64(group.jobsPerWorker)
	want := min(backlog.Pending/perWorker, int64(group.max))

	if backlog.Pending%perWorker != 0 {
		want++
	}

	want = max(want, min(backlog.Reserved, int64(live)))

	return min(max(int(want), group.min), group.max)
}

// Process is a started worker; *procgroup.Group is one.
type Process interface {
	PID() int
	Done() <-chan struct{}
	ExitCode() int
	Err() error
	Signal(sig syscall.Signal) error
	Stop(ctx context.Context, grace time.Duration) error
}

// Deps are the effects of a Scaler or a Fixed.
type Deps struct {
	// Start starts a worker with argv.
	Start func(argv []string) (Process, error)
	// Clock tells the time and times the end of a crash pause.
	Clock clock.Clock
	// Emit reports an event.
	Emit func(Event)
}

// Reading is one read of a group's backlog: the depths of its queues in the
// group's order, or why they could not be read.
type Reading struct {
	Depths []Depth
	Err    error
}

type worker struct {
	proc     Process
	started  time.Time
	draining bool
}

// pool is one group's live workers and what scaling them up or down has in
// common: starting, draining, reaping, crash pauses and status reports. It
// is not safe for concurrent use.
type pool struct {
	group   Group
	workers Workers
	deps    Deps
	// live holds every worker that has not exited, draining ones
	// included, oldest first.
	live        []*worker
	crashes     int
	pausedUntil time.Time
	reported    *Status
	exited      chan struct{}
}

func newPool(group Group, workers Workers, deps Deps) pool {
	return pool{
		group:       group,
		workers:     workers,
		deps:        deps,
		live:        nil,
		crashes:     0,
		pausedUntil: time.Time{},
		reported:    nil,
		exited:      make(chan struct{}, 1),
	}
}

// Scaler owns the workers of one group on a probed connection: it starts and
// drains them as the backlog changes. It is not safe for concurrent use; Run
// drives it from one goroutine.
type Scaler struct {
	pool

	below int
	// backlog is the last successful reading's backlog; nil before the
	// first.
	backlog *Backlog
	// probeErr is why the last reading failed; empty when it did not.
	probeErr string
}

// NewScaler returns the scaler of group, starting workers as workers says.
func NewScaler(group Group, workers Workers, deps Deps) *Scaler {
	return &Scaler{pool: newPool(group, workers, deps), below: 0, backlog: nil, probeErr: ""}
}

// Run applies every reading and drain request until ctx is done or starting
// or signalling a worker fails. It leaves the workers running; Shutdown stops
// them.
func (s *Scaler) Run(ctx context.Context, readings <-chan Reading, drains <-chan struct{}) error {
	for {
		var err error

		select {
		case <-ctx.Done():
			return nil
		case reading := <-readings:
			err = s.Observe(reading)
		case <-drains:
			err = s.DrainAll()
		case <-s.exited:
			s.reap()
			s.report()
		}

		if err != nil {
			return err
		}
	}
}

// DrainAll asks every worker that is not draining yet to finish its current
// job and exit, as after a code change. Readings start fresh workers as
// needed.
func (s *Scaler) DrainAll() error {
	defer s.report()

	return s.drainAll()
}

// Observe takes note of exited workers, then scales to a reading: up at once,
// down by one worker per reading once cooldown readings in a row wanted
// fewer. A reading that failed changes no worker; the status reports it.
func (s *Scaler) Observe(reading Reading) error {
	s.reap()
	defer s.report()

	if reading.Err != nil {
		s.probeErr = reading.Err.Error()

		return nil
	}

	s.probeErr = ""
	totals := TotalsOf(reading.Depths)
	s.backlog = &Backlog{Pending: totals.Pending, Running: totals.Reserved, Delayed: totals.Delayed}

	live := len(s.live)
	want := Target(totals, live, s.group)

	switch {
	case want > live:
		s.below = 0

		return s.startWorkers(want-live, reading.Depths)
	case want < live:
		s.below++
		if s.below >= s.group.cooldown {
			return s.drainNewest()
		}
	default:
		s.below = 0
	}

	return nil
}

func (s *pool) drainAll() error {
	for _, w := range s.live {
		if w.draining {
			continue
		}

		err := s.drain(w)
		if err != nil {
			return err
		}
	}

	return nil
}

// Shutdown sends SIGTERM to every worker not draining yet, waits up to grace
// for all of them or until ctx ends, then kills what is left.
func (s *Scaler) Shutdown(ctx context.Context, grace time.Duration) error {
	defer s.report()

	return s.shutdown(ctx, grace)
}

func (s *pool) shutdown(ctx context.Context, grace time.Duration) error {
	errs := make([]error, len(s.live))

	var stopping sync.WaitGroup

	for index, live := range s.live {
		if live.draining {
			stopping.Go(func() { errs[index] = killAfter(ctx, live.proc, grace) })

			continue
		}

		live.draining = true

		stopping.Go(func() { errs[index] = stopProcess(ctx, live.proc, grace) })
	}

	stopping.Wait()
	s.reap()

	err := errors.Join(errs...)
	if err != nil {
		return fmt.Errorf("stop workers of queue group %q: %w", s.group.name, err)
	}

	return nil
}

func stopProcess(ctx context.Context, proc Process, grace time.Duration) error {
	err := proc.Stop(ctx, grace)
	if err != nil {
		return fmt.Errorf("stop worker pid %d: %w", proc.PID(), err)
	}

	return nil
}

// killAfter kills proc, which was asked to exit already, unless it exits
// within grace or before ctx ends.
func killAfter(ctx context.Context, proc Process, grace time.Duration) error {
	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-proc.Done():
		return nil
	case <-timer.C:
	case <-ctx.Done():
	}

	err := proc.Signal(syscall.SIGKILL)
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill worker pid %d: %w", proc.PID(), err)
	}

	<-proc.Done()

	return nil
}

func (s *pool) startWorkers(n int, depths []Depth) error {
	if s.paused() {
		return nil
	}

	for range n {
		argv := s.workers.argv(s.group, depths)

		proc, err := s.deps.Start(argv)
		if err != nil {
			return fmt.Errorf("start a worker of queue group %q: %w", s.group.name, err)
		}

		started := s.deps.Clock.Now()
		s.live = append(s.live, &worker{proc: proc, started: started, draining: false})

		go s.notifyExit(proc)

		event := s.event(EventWorkerStarted, started)
		event.PID = proc.PID()
		s.deps.Emit(event)
	}

	return nil
}

func (s *pool) notifyExit(proc Process) {
	<-proc.Done()

	select {
	case s.exited <- struct{}{}:
	default:
	}
}

func (s *pool) drainNewest() error {
	for _, live := range slices.Backward(s.live) {
		if !live.draining {
			return s.drain(live)
		}
	}

	return nil
}

func (s *pool) drain(target *worker) error {
	err := target.proc.Signal(syscall.SIGTERM)
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("drain a worker of queue group %q: %w", s.group.name, err)
	}

	target.draining = true

	event := s.event(EventWorkerDraining, s.deps.Clock.Now())
	event.PID = target.proc.PID()
	s.deps.Emit(event)

	return nil
}

// reap drops the workers that have exited and counts crashes: exits of
// workers that were not draining, within supervise.HealthyUptime of their
// start.
func (s *pool) reap() {
	now := s.deps.Clock.Now()
	kept := s.live[:0]

	for _, w := range s.live {
		select {
		case <-w.proc.Done():
			s.exit(w, now)
		default:
			kept = append(kept, w)
		}
	}

	clear(s.live[len(kept):])
	s.live = kept
}

func (s *pool) exit(gone *worker, now time.Time) {
	uptime := now.Sub(gone.started)

	exited := s.event(EventWorkerExited, now)
	exited.PID = gone.proc.PID()
	exited.Exit = supervise.ExitOf(gone.proc, uptime)
	s.deps.Emit(exited)

	switch {
	case gone.draining:
		return
	case uptime >= supervise.HealthyUptime:
		s.crashes = 0

		return
	}

	s.crashes++
	if s.crashes < crashLimit {
		return
	}

	s.crashes = 0
	s.pausedUntil = now.Add(crashPause)
	paused := s.event(EventPaused, now)
	paused.Delay = supervise.Millis(crashPause)
	s.deps.Emit(paused)
}

func (s *pool) paused() bool {
	return s.deps.Clock.Now().Before(s.pausedUntil)
}

func (s *pool) status(mode scaling.Mode, backlog *Backlog) Status {
	draining := 0

	for _, w := range s.live {
		if w.draining {
			draining++
		}
	}

	return Status{
		Backlog:    backlog,
		Connection: s.workers.Connection.name,
		Scaling:    mode,
		Workers:    len(s.live),
		Draining:   draining,
		ProbeError: "",
	}
}

// publish emits status when it differs from the last one emitted.
func (s *pool) publish(status Status) {
	if status.equal(s.reported) {
		return
	}

	s.reported = &status

	event := s.event(EventStatus, s.deps.Clock.Now())
	event.Status = &status
	s.deps.Emit(event)
}

// report emits the group's status when it changed. Nothing is reported
// before the first reading, successful or not.
func (s *Scaler) report() {
	if s.backlog == nil && s.probeErr == "" {
		return
	}

	var backlog *Backlog

	if s.backlog != nil {
		last := *s.backlog
		backlog = &last
	}

	status := s.status(scaling.Auto, backlog)
	status.ProbeError = s.probeErr
	s.publish(status)
}

func (s *pool) event(kind EventKind, at time.Time) Event {
	return Event{Status: nil, Exit: nil, At: at, Kind: kind, Group: s.group.name, PID: 0, Delay: 0}
}
