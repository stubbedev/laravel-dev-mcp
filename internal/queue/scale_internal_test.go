//go:build unix

package queue

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/clock/clocktest"
	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/queue/scaling"
	"github.com/stubbedev/laraveld/internal/supervise"
)

const (
	testGroupName = "default"
	testPollEvery = 5 * time.Second
	sigtermExit   = 143
)

var errProbeDown = errors.New("probe down")

func testConnection(driver Driver) Connection {
	spec, ok := kindOf(driver).(driverSpec)
	if !ok {
		panic("no workers run on test driver " + driver)
	}

	return Connection{
		name:   testConnName,
		driver: driver,
		queue:  testQueue,
		config: nil,
		cut:    cutoffs{retryAfter: defaultRetryAfter, staleAfter: staleAfter},
		spec:   spec,
	}
}

func newTestGroup(t *testing.T, conn Connection, edits ...func(*devconfig.Group)) Group {
	t.Helper()

	cfg := devconfig.DefaultGroup()
	for _, edit := range edits {
		edit(&cfg)
	}

	group, err := NewGroup(testGroupName, cfg, conn)
	if err != nil {
		t.Fatalf("NewGroup: %v", err)
	}

	return group
}

type targetCase struct {
	name    string
	backlog Totals
	live    int
	group   Group
	want    int
}

func targetCases(group, floor Group) []targetCase {
	return []targetCase{
		{name: "empty", backlog: backlogOf(0, 0, 0), live: 0, group: group, want: 0},
		{name: "empty keeps min", backlog: backlogOf(0, 0, 0), live: 0, group: floor, want: 1},
		{name: "one job", backlog: backlogOf(1, 0, 0), live: 0, group: group, want: 1},
		{name: "exactly one worker's worth", backlog: backlogOf(10, 0, 0), live: 0, group: group, want: 1},
		{name: "rounds up", backlog: backlogOf(11, 0, 0), live: 0, group: group, want: 2},
		{name: "large backlog clamps to max", backlog: backlogOf(1_000_000, 0, 0), live: 0, group: group, want: 3},
		{name: "delayed jobs alone want nothing", backlog: backlogOf(0, 0, 50), live: 0, group: group, want: 0},
		{name: "in flight keeps live workers", backlog: backlogOf(0, 2, 0), live: 3, group: group, want: 2},
		{name: "in flight keeps no more than live", backlog: backlogOf(0, 5, 0), live: 1, group: group, want: 1},
		{name: "in flight never adds a worker", backlog: backlogOf(0, 2, 0), live: 0, group: group, want: 0},
		{name: "in flight above pending", backlog: backlogOf(1, 3, 0), live: 3, group: group, want: 3},
		{name: "in flight clamped to max", backlog: backlogOf(0, 9, 0), live: 9, group: group, want: 3},
	}
}

func backlogOf(pending, reserved, delayed int64) Totals {
	return Totals{Pending: pending, Reserved: reserved, Delayed: delayed}
}

func TestTarget(t *testing.T) {
	t.Parallel()

	group := newTestGroup(t, testConnection(DriverRedis), maxThree)
	floor := newTestGroup(t, testConnection(DriverRedis), maxThree, func(g *devconfig.Group) { g.Min = 1 })

	for _, targetCase := range targetCases(group, floor) {
		got := Target(targetCase.backlog, targetCase.live, targetCase.group)
		if got != targetCase.want {
			t.Errorf("%s: Target(%+v, %d) = %d, want %d",
				targetCase.name, targetCase.backlog, targetCase.live, got, targetCase.want)
		}
	}
}

func TestNewGroupRejectsWhatValidateRejects(t *testing.T) {
	t.Parallel()

	cfg := devconfig.DefaultGroup()
	cfg.JobsPerWorker = 0

	_, err := NewGroup(testGroupName, cfg, testConnection(DriverRedis))

	cfgErr, ok := errors.AsType[*devconfig.Error](err)
	if !errors.Is(err, errInvalidGroup) || !ok || cfgErr.Pointer != devconfig.PointerJobsPerWorker ||
		!strings.Contains(err.Error(), strconv.Quote(testGroupName)) {
		t.Fatalf("NewGroup = %v, want the group named and Validate's error at %s", err, devconfig.PointerJobsPerWorker)
	}
}

func TestNewGroupDefaults(t *testing.T) {
	t.Parallel()

	redis := newTestGroup(t, testConnection(DriverRedis))
	if !slices.Equal(redis.Queues(), []string{testQueue}) || redis.maxTime != 0 {
		t.Errorf(
			"redis group queues %q, max time %d; want the connection's queue and none",
			redis.Queues(),
			redis.maxTime,
		)
	}

	database := newTestGroup(t, testConnection(DriverDatabase))
	if database.maxTime != databaseMaxTime {
		t.Errorf("database group max time %d, want %d", database.maxTime, databaseMaxTime)
	}

	explicit := devconfig.Seconds(0)
	none := newTestGroup(t, testConnection(DriverDatabase), func(g *devconfig.Group) { g.MaxTime = &explicit })

	if none.maxTime != 0 {
		t.Errorf("database group with max_time 0s has max time %d, want 0", none.maxTime)
	}
}

type fakeProc struct {
	pid      int
	done     chan struct{}
	code     int
	signals  []syscall.Signal
	stopped  bool
	finished bool
}

func (f *fakeProc) PID() int              { return f.pid }
func (f *fakeProc) Done() <-chan struct{} { return f.done }
func (f *fakeProc) ExitCode() int {
	<-f.done

	return f.code
}

func (f *fakeProc) Err() error {
	<-f.done

	return nil
}

func (f *fakeProc) Signal(sig syscall.Signal) error {
	f.signals = append(f.signals, sig)

	return nil
}

func (f *fakeProc) Stop(context.Context, time.Duration) error {
	f.stopped = true
	f.exit(sigtermExit)

	return nil
}

func (f *fakeProc) exit(code int) {
	if f.finished {
		return
	}

	f.code, f.finished = code, true
	close(f.done)
}

type harness struct {
	t      *testing.T
	clock  *clocktest.Fake
	procs  []*fakeProc
	argvs  [][]string
	events []Event
	scaler *Scaler
}

func newHarness(t *testing.T, group Group) *harness {
	t.Helper()

	rig := &harness{t: t, clock: clocktest.New(time.Unix(testNow, 0)), procs: nil, argvs: nil, events: nil, scaler: nil}
	workers := Workers{Command: testCommand(), Connection: testConnection(DriverRedis), EnvName: ""}
	rig.scaler = NewScaler(group, workers, rig.deps())

	t.Cleanup(func() {
		for _, proc := range rig.procs {
			proc.exit(0)
		}
	})

	return rig
}

//nolint:ireturn // the fake stands in for Deps.Start, which returns a Process
func (h *harness) start(argv []string) (Process, error) {
	proc := &fakeProc{
		pid:      len(h.procs) + 1,
		done:     make(chan struct{}),
		code:     0,
		signals:  nil,
		stopped:  false,
		finished: false,
	}
	h.procs = append(h.procs, proc)
	h.argvs = append(h.argvs, argv)

	return proc, nil
}

func (h *harness) emit(event Event) { h.events = append(h.events, event) }

func (h *harness) deps() Deps { return Deps{Start: h.start, Clock: h.clock, Emit: h.emit} }

func (h *harness) observe(pending, reserved int64) {
	h.t.Helper()

	depths := []Depth{{Queue: testQueue, Pending: pending, Reserved: reserved, Delayed: 0, NextDue: time.Time{}}}

	err := h.scaler.Observe(Reading{Depths: depths, Err: nil})
	if err != nil {
		h.t.Fatalf("Observe: %v", err)
	}
}

func (h *harness) observeError() {
	h.t.Helper()

	err := h.scaler.Observe(Reading{Depths: nil, Err: errProbeDown})
	if err != nil {
		h.t.Fatalf("Observe: %v", err)
	}
}

func (h *harness) advance(d time.Duration) { h.clock.Advance(d) }

// signalled lists the pid of every signal sent, in pid order.
func (h *harness) signalled() []int {
	var pids []int

	for _, proc := range h.procs {
		for range proc.signals {
			pids = append(pids, proc.pid)
		}
	}

	return pids
}

func (h *harness) requireStarted(want int) {
	h.t.Helper()

	if got := len(h.procs); got != want {
		h.t.Fatalf("started %d workers, want %d", got, want)
	}
}

func (h *harness) requireSignalled(want ...int) {
	h.t.Helper()

	if got := h.signalled(); !slices.Equal(got, want) {
		h.t.Fatalf("signalled pids %v, want %v", got, want)
	}
}

func (h *harness) kinds() []EventKind {
	kinds := make([]EventKind, len(h.events))
	for i, event := range h.events {
		kinds[i] = event.Kind
	}

	return kinds
}

func maxThree(g *devconfig.Group) { g.Max = 3 }

func TestScalerScalesUpAtOnce(t *testing.T) {
	t.Parallel()

	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis), maxThree))

	rig.observe(0, 0)
	rig.requireStarted(0)

	rig.observe(25, 0)
	rig.requireStarted(3)

	rig.observe(25, 0)
	rig.requireStarted(3)

	if !slices.Contains(rig.argvs[0], "--queue="+testQueue) {
		t.Fatalf("worker argv %q has no --queue=%s", rig.argvs[0], testQueue)
	}
}

func TestScalerScalesDownAfterCooldownOnePerPoll(t *testing.T) {
	t.Parallel()

	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis), maxThree))
	rig.observe(25, 0)

	rig.observe(0, 0)
	rig.observe(0, 0)
	rig.requireSignalled()

	rig.observe(0, 0)
	rig.requireSignalled(3)

	rig.observe(0, 0)
	rig.requireSignalled(2, 3)

	rig.observe(0, 0)
	rig.requireSignalled(1, 2, 3)

	rig.observe(0, 0)
	rig.requireSignalled(1, 2, 3)

	for _, proc := range rig.procs {
		proc.exit(sigtermExit)
	}

	rig.observe(0, 0)
	rig.requireStarted(3)

	if status := rig.events[len(rig.events)-1].Status; status == nil || status.Workers != 0 {
		t.Fatalf("last event %+v, want a status of 0 workers", rig.events[len(rig.events)-1])
	}
}

func TestScalerCooldownRestartsWhenTheBacklogReturns(t *testing.T) {
	t.Parallel()

	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis), maxThree))
	rig.observe(25, 0)

	rig.observe(0, 0)
	rig.observe(0, 0)
	rig.observe(25, 0)
	rig.observe(0, 0)
	rig.observe(0, 0)
	rig.requireSignalled()
}

func TestScalerKeepsWorkersWithJobsInFlight(t *testing.T) {
	t.Parallel()

	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis), maxThree))
	rig.observe(25, 0)

	for range 10 {
		rig.observe(0, 3)
	}

	rig.requireSignalled()
}

func TestScalerDoesNotReplaceOrResignalDrainingWorkers(t *testing.T) {
	t.Parallel()

	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis), maxThree))
	rig.observe(25, 0)

	for range 3 {
		rig.observe(0, 0)
	}

	rig.requireSignalled(3)

	rig.observe(25, 0)
	rig.requireStarted(3)

	err := rig.scaler.DrainAll()
	if err != nil {
		t.Fatalf("DrainAll: %v", err)
	}

	rig.requireSignalled(1, 2, 3)

	rig.observe(25, 0)
	rig.requireStarted(3)

	rig.procs[0].exit(sigtermExit)
	rig.observe(25, 0)
	rig.requireStarted(4)
	rig.requireSignalled(1, 2, 3)
}

func TestScalerPausesAfterThreeCrashes(t *testing.T) {
	t.Parallel()

	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis)))
	rig.observe(5, 0)

	for crash := range crashLimit {
		rig.advance(time.Second)
		rig.procs[crash].exit(1)
		rig.observe(5, 0)
	}

	rig.requireStarted(crashLimit)

	if !slices.Contains(rig.kinds(), EventPaused) {
		t.Fatalf("events %v, want a pause", rig.kinds())
	}

	rig.advance(crashPause - time.Second)
	rig.observe(5, 0)
	rig.requireStarted(crashLimit)

	rig.advance(time.Second)
	rig.observe(5, 0)
	rig.requireStarted(crashLimit + 1)
}

func TestScalerLateExitIsNotACrash(t *testing.T) {
	t.Parallel()

	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis)))
	rig.observe(5, 0)

	for exit := range crashLimit + 1 {
		rig.advance(supervise.HealthyUptime)
		rig.procs[exit].exit(0)
		rig.observe(5, 0)
	}

	rig.requireStarted(crashLimit + 2)

	if slices.Contains(rig.kinds(), EventPaused) {
		t.Fatalf("events %v, want no pause", rig.kinds())
	}
}

func TestScalerReportsAProbeErrorBeforeTheFirstReading(t *testing.T) {
	t.Parallel()

	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis), maxThree))
	rig.observeError()
	rig.requireStarted(0)

	if status := rig.lastStatus(); len(rig.events) != 1 || status.Backlog != nil ||
		status.ProbeError != errProbeDown.Error() || status.Idle() {
		t.Fatalf("events %v, status %+v; want one status with the probe error and no backlog", rig.kinds(), status)
	}

	rig.observe(0, 0)

	if status := rig.lastStatus(); status.ProbeError != "" || status.Backlog == nil {
		t.Fatalf("status %+v after a successful reading, want a backlog and no probe error", status)
	}
}

func TestScalerProbeErrorChangesNoWorkerAndIsReportedOnce(t *testing.T) {
	t.Parallel()

	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis), maxThree))
	rig.observe(25, 0)
	rig.observe(0, 0)
	rig.observe(0, 0)

	events := len(rig.events)

	for range 10 {
		rig.observeError()
	}

	rig.requireStarted(3)
	rig.requireSignalled()

	status := rig.lastStatus()
	if len(rig.events) != events+1 || status.ProbeError != errProbeDown.Error() || status.Backlog == nil ||
		status.Pending != 0 {
		t.Fatalf("probe errors emitted %v, status %+v; want one status keeping the last backlog",
			rig.kinds()[events:], status)
	}

	rig.observe(0, 0)
	rig.requireSignalled(3)
}

func TestScalerReportsStatusOnlyOnChange(t *testing.T) {
	t.Parallel()

	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis), maxThree))
	rig.observe(25, 0)
	rig.observe(25, 0)
	rig.observe(25, 0)

	want := []EventKind{EventWorkerStarted, EventWorkerStarted, EventWorkerStarted, EventStatus}
	if !slices.Equal(rig.kinds(), want) {
		t.Fatalf("events %v, want %v", rig.kinds(), want)
	}

	got := rig.events[len(rig.events)-1].String()
	if want := "queue default: 3 workers, 25 pending, 0 running, 0 delayed"; got != want {
		t.Fatalf("status line %q, want %q", got, want)
	}
}

func TestScalerShutdownDoesNotResignalDrainingWorkers(t *testing.T) {
	t.Parallel()

	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis), maxThree))
	rig.observe(25, 0)

	for range 3 {
		rig.observe(0, 0)
	}

	rig.procs[2].exit(sigtermExit)

	err := rig.scaler.Shutdown(t.Context(), time.Minute)
	if err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	rig.requireSignalled(3)

	if !rig.procs[0].stopped || !rig.procs[1].stopped || rig.procs[2].stopped {
		t.Fatalf("stopped %v %v %v, want the running workers stopped and the draining one left alone",
			rig.procs[0].stopped, rig.procs[1].stopped, rig.procs[2].stopped)
	}

	exited := 0

	for _, event := range rig.events {
		if event.Kind == EventWorkerExited {
			exited++
		}
	}

	if exited != 3 {
		t.Fatalf("%d worker_exited events, want 3", exited)
	}
}

func TestStatusLine(t *testing.T) {
	t.Parallel()

	event := Event{
		Status: &Status{
			Backlog:    &Backlog{Pending: 37, Running: 2, Delayed: 5},
			Connection: testConnName,
			Scaling:    scaling.Auto,
			Workers:    2,
			Draining:   1,
			ProbeError: "",
		},
		Exit:  nil,
		At:    time.Unix(testNow, 0),
		Kind:  EventStatus,
		Group: testGroupName,
		PID:   0,
		Delay: 0,
	}

	want := "queue default: 2 workers (1 draining), 37 pending, 2 running, 5 delayed"
	if got := event.String(); got != want {
		t.Fatalf("status line %q, want %q", got, want)
	}

	event.ProbeError = errProbeDown.Error()
	if got := event.String(); got != want+", probe failed" {
		t.Fatalf("status line %q, want %q", got, want+", probe failed")
	}
}
