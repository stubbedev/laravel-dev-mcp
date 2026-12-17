//go:build unix

package supervise

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/clock/clocktest"
	"github.com/stubbedev/laraveld/internal/procgroup"
	"github.com/stubbedev/laraveld/internal/testwait"
	"github.com/stubbedev/laraveld/internal/watch"
	"github.com/stubbedev/laraveld/internal/watch/watchtest"
)

const (
	testGrace   = time.Second
	testName    = "worker"
	crashCode   = 3
	sleepLong   = "exec sleep 300"
	eventBuffer = 64
	killedCode  = 128 + int(syscall.SIGKILL)
)

var (
	errWatchGone = errors.New("inotify gone")
	errNoPHP     = errors.New("no php")
)

type startFunc = func(ctx context.Context, stderr io.Writer) (*procgroup.Group, error)

type onChangeFunc = func(ctx context.Context, b watch.Batch, g *procgroup.Group) Action

type runner struct {
	t        *testing.T
	clock    *clocktest.Fake
	events   chan Event
	cancel   context.CancelFunc
	finished chan struct{}
	err      error
	restarts chan chan<- struct{}
}

func supervise(t *testing.T, start startFunc, changes <-chan watch.Batch, onChange onChangeFunc) *runner {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	events := make(chan Event, eventBuffer)

	sup := &runner{
		t:        t,
		clock:    clocktest.New(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)),
		events:   events,
		cancel:   cancel,
		finished: make(chan struct{}),
		err:      nil,
		restarts: make(chan chan<- struct{}),
	}

	proc := Process{
		Name:     testName,
		Start:    start,
		Stderr:   io.Discard,
		Changes:  changes,
		OnChange: onChange,
		Restarts: sup.restarts,
		Grace:    testGrace,
		Events:   func(event Event) { events <- event },
	}

	go func() {
		defer close(sup.finished)

		sup.err = Run(ctx, proc, sup.clock)
	}()

	t.Cleanup(func() {
		cancel()
		testwait.Closed(t, sup.finished)
	})

	return sup
}

func shStart(script string, stdout io.Writer) startFunc {
	return func(_ context.Context, stderr io.Writer) (*procgroup.Group, error) {
		return procgroup.Start(procgroup.Spec{
			Argv:   []string{"sh", "-c", script},
			Dir:    "",
			Env:    nil,
			Stdout: stdout,
			Stderr: stderr,
		})
	}
}

func (sup *runner) next(want Kind) Event {
	sup.t.Helper()

	event, _ := testwait.Receive(sup.t, sup.events)
	if event.Kind != want {
		sup.t.Fatalf("event %s, want %s", event, want)
	}

	if event.Name != testName {
		sup.t.Fatalf("event name %q, want %q", event.Name, testName)
	}

	return event
}

func (sup *runner) restarted(reason Reason, previous Event) Event {
	sup.t.Helper()

	event := sup.next(Restarted)
	if event.Reason != reason {
		sup.t.Fatalf("restart reason %q, want %q", event.Reason, reason)
	}

	if event.PID == previous.PID {
		sup.t.Fatalf("restarted with pid %d, the same as before", event.PID)
	}

	return event
}

func (sup *runner) fire(want time.Duration) {
	sup.t.Helper()

	sup.clock.Next(sup.t, want).Fire()
}

func (sup *runner) result() error {
	sup.t.Helper()

	testwait.Closed(sup.t, sup.finished)

	return sup.err
}

func (sup *runner) stop(running Event) {
	sup.t.Helper()

	sup.cancel()

	stopped := sup.next(Stopped)
	if stopped.PID != running.PID {
		sup.t.Fatalf("stopped pid %d, want %d", stopped.PID, running.PID)
	}

	err := sup.result()
	if err != nil {
		sup.t.Fatalf("run after cancel: %v", err)
	}

	testwait.Gone(sup.t, running.PID)
}

func (sup *runner) crash(previous Event, crashes int, delay time.Duration) Event {
	sup.t.Helper()

	sup.requireExit(crashCode)

	backoff := sup.next(Backoff)
	if backoff.Crashes != crashes || time.Duration(backoff.Delay) != delay {
		sup.t.Fatalf("backoff after crash %d: %s, want crashes=%d delay=%v", crashes, backoff, crashes, delay)
	}

	sup.fire(delay)

	return sup.restarted(ReasonRetry, previous)
}

func (sup *runner) crashUntilGaveUp(started Event) Event {
	sup.t.Helper()

	running := started

	for crash := range MaxCrashes - 1 {
		delay := clock.Backoff(crash + 1)

		running = sup.crash(running, crash+1, delay)
	}

	sup.requireExit(crashCode)

	gaveUp := sup.next(GaveUp)
	if gaveUp.Exit == nil || gaveUp.Code != crashCode || gaveUp.Crashes != MaxCrashes {
		sup.t.Fatalf("gave up with %s, want exit code %d after %d crashes", gaveUp, crashCode, MaxCrashes)
	}

	sup.clock.NoNext(sup.t)

	return gaveUp
}

func (sup *runner) requireExit(code int) Event {
	sup.t.Helper()

	exited := sup.next(Exited)
	if exited.Exit == nil || exited.Code != code {
		sup.t.Fatalf("exited with %s, want exit code %d", exited, code)
	}

	return exited
}

func lineReader(t *testing.T) (*bufio.Reader, *os.File) {
	t.Helper()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}

	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})

	deadlineErr := reader.SetReadDeadline(time.Now().Add(testwait.Timeout))
	if deadlineErr != nil {
		t.Fatalf("set read deadline: %v", deadlineErr)
	}

	return bufio.NewReader(reader), writer
}

func readLine(t *testing.T, reader *bufio.Reader) string {
	t.Helper()

	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read line from child: %v", err)
	}

	return strings.TrimSpace(line)
}

func TestChangeRestartsWithNewPID(t *testing.T) {
	t.Parallel()

	changes := make(chan watch.Batch, 1)
	sup := supervise(t, shStart(sleepLong, nil), changes, nil)

	started := sup.next(Started)

	paths := []string{"app/a.php", "app/b.php", "app/c.php", "app/d.php", "app/e.php", "app/f.php"}
	changes <- watchtest.Batch(paths...)

	restarted := sup.restarted(ReasonChange, started)
	if !slices.Equal(restarted.Paths, paths[:maxReportedPaths]) {
		t.Fatalf("restart paths %q, want %q", restarted.Paths, paths[:maxReportedPaths])
	}

	testwait.Gone(t, started.PID)
	sup.stop(restarted)
}

func (sup *runner) requestRestart() <-chan struct{} {
	sup.t.Helper()

	done := make(chan struct{})

	select {
	case sup.restarts <- done:
	case <-time.After(testwait.Timeout):
		sup.t.Fatalf("restart request not taken within %v", testwait.Timeout)
	}

	return done
}

func TestARestartRequestRestartsAndIsAnsweredOnceStarted(t *testing.T) {
	t.Parallel()

	sup := supervise(t, shStart(sleepLong, nil), nil, nil)

	started := sup.next(Started)
	done := sup.requestRestart()
	restarted := sup.restarted(ReasonRequest, started)

	testwait.Closed(t, done)
	testwait.Gone(t, started.PID)
	sup.stop(restarted)
}

func TestARestartRequestStartsAProcessThatGaveUp(t *testing.T) {
	t.Parallel()

	changes := make(chan watch.Batch, 1)
	sup := supervise(t, shStart("exit "+strconv.Itoa(crashCode), nil), changes, nil)

	gaveUp := sup.crashUntilGaveUp(sup.next(Started))
	done := sup.requestRestart()

	sup.restarted(ReasonRequest, gaveUp)
	testwait.Closed(t, done)
}

func TestChangeDuringSlowStopRestartsOnceMore(t *testing.T) {
	t.Parallel()

	reader, writer := lineReader(t)
	changes := make(chan watch.Batch, 1)

	var asked atomic.Int32

	onChange := func(context.Context, watch.Batch, *procgroup.Group) Action {
		asked.Add(1)

		return Restart
	}

	script := "trap 'echo term' TERM; echo ready; while :; do sleep 0.05; done"
	sup := supervise(t, shStart(script, writer), changes, onChange)

	started := sup.next(Started)

	if got := readLine(t, reader); got != "ready" {
		t.Fatalf("child printed %q, want ready", got)
	}

	changes <- watchtest.Batch("app/first.php")

	if got := readLine(t, reader); got != "term" {
		t.Fatalf("child printed %q, want term", got)
	}

	changes <- watchtest.Batch("app/second.php")

	first := sup.restarted(ReasonChange, started)
	second := sup.restarted(ReasonChange, first)

	if !slices.Equal(second.Paths, []string{"app/second.php"}) {
		t.Fatalf("second restart paths %q, want app/second.php", second.Paths)
	}

	sup.stop(second)

	if got := asked.Load(); got != 2 {
		t.Fatalf("OnChange asked %d times, want 2", got)
	}
}

func TestCancelDuringRestartKeepsTheGraceAndStartsNothing(t *testing.T) {
	t.Parallel()

	reader, writer := lineReader(t)
	changes := make(chan watch.Batch, 1)
	groups := make(chan *procgroup.Group, 2)
	start := shStart("trap 'echo term; sleep 0.3; exit 0' TERM; echo ready; while :; do sleep 0.05; done", writer)

	sup := supervise(t, func(ctx context.Context, stderr io.Writer) (*procgroup.Group, error) {
		group, err := start(ctx, stderr)
		if err == nil {
			groups <- group
		}

		return group, err
	}, changes, nil)

	sup.next(Started)

	group, _ := testwait.Receive(t, groups)

	if got := readLine(t, reader); got != "ready" {
		t.Fatalf("child printed %q, want ready", got)
	}

	changes <- watchtest.Batch("app/a.php")

	if got := readLine(t, reader); got != "term" {
		t.Fatalf("child printed %q, want term", got)
	}

	sup.cancel()

	if stopped := sup.next(Stopped); stopped.PID != 0 {
		t.Fatalf("stopped pid %d, want none", stopped.PID)
	}

	err := sup.result()
	if err != nil {
		t.Fatalf("run after cancel: %v", err)
	}

	testwait.Closed(t, group.Done())

	if code := group.ExitCode(); code != 0 {
		t.Fatalf("child exit code %d, want 0 from its TERM trap", code)
	}

	if len(groups) != 0 {
		t.Fatal("a new process was started after cancel")
	}
}

func TestIgnoreKeepsTheProcessRunning(t *testing.T) {
	t.Parallel()

	changes := make(chan watch.Batch, 1)
	asked := make(chan int, 1)

	onChange := func(_ context.Context, _ watch.Batch, group *procgroup.Group) Action {
		asked <- group.PID()

		return Ignore
	}

	sup := supervise(t, shStart(sleepLong, nil), changes, onChange)

	started := sup.next(Started)

	changes <- watchtest.Batch("app/a.php")

	if pid, _ := testwait.Receive(t, asked); pid != started.PID {
		t.Fatalf("OnChange got pid %d, want %d", pid, started.PID)
	}

	sup.stop(started)
}

func TestCrashLoopBacksOffGivesUpAndRestartsOnChange(t *testing.T) {
	t.Parallel()

	const printed = 25

	script := fmt.Sprintf(
		`i=1; while [ $i -le %d ]; do echo "line$i" >&2; i=$((i+1)); done; exit %d`, printed, crashCode,
	)
	changes := make(chan watch.Batch, 1)
	sup := supervise(t, shStart(script, nil), changes, nil)

	gaveUp := sup.crashUntilGaveUp(sup.next(Started))

	want := make([]string, 0, stderrLines)
	for i := printed - stderrLines + 1; i <= printed; i++ {
		want = append(want, "line"+strconv.Itoa(i))
	}

	if !slices.Equal(gaveUp.Stderr, want) {
		t.Fatalf("gave up with stderr %q, want %q", gaveUp.Stderr, want)
	}

	changes <- watchtest.Batch("app/fixed.php")

	restarted := sup.restarted(ReasonChange, gaveUp)
	sup.crash(restarted, 1, time.Second)
	sup.requireExit(crashCode)
	sup.next(Backoff)
	sup.clock.Next(t, 2*time.Second)

	sup.cancel()
	sup.next(Stopped)

	err := sup.result()
	if err != nil {
		t.Fatalf("run after cancel: %v", err)
	}
}

func TestCrashLoopWithoutWatchingReturnsErrGaveUp(t *testing.T) {
	t.Parallel()

	sup := supervise(t, shStart("exit "+strconv.Itoa(crashCode), nil), nil, nil)

	sup.crashUntilGaveUp(sup.next(Started))
	sup.next(Stopped)

	err := sup.result()
	if !errors.Is(err, ErrGaveUp) {
		t.Fatalf("run returned %v, want %v", err, ErrGaveUp)
	}
}

func TestHealthyExitRestartsAtOnceAndResetsCrashes(t *testing.T) {
	t.Parallel()

	sup := supervise(t, shStart(sleepLong, nil), nil, nil)

	started := sup.next(Started)
	kill(t, started.PID)
	sup.requireExit(killedCode)

	if backoff := sup.next(Backoff); backoff.Crashes != 1 {
		t.Fatalf("backoff %s, want crashes=1", backoff)
	}

	sup.fire(time.Second)
	retried := sup.restarted(ReasonRetry, started)

	sup.clock.Advance(HealthyUptime)
	kill(t, retried.PID)

	exited := sup.requireExit(killedCode)
	if time.Duration(exited.Uptime) != HealthyUptime {
		t.Fatalf("uptime %v, want %v", exited.Uptime, HealthyUptime)
	}

	restarted := sup.restarted(ReasonExit, retried)
	sup.clock.NoNext(sup.t)

	kill(t, restarted.PID)
	sup.requireExit(killedCode)

	if backoff := sup.next(Backoff); backoff.Crashes != 1 || time.Duration(backoff.Delay) != time.Second {
		t.Fatalf("backoff %s, want crashes=1 delay=1s", backoff)
	}

	sup.clock.Next(t, time.Second)
	sup.cancel()
	sup.next(Stopped)

	err := sup.result()
	if err != nil {
		t.Fatalf("run after cancel: %v", err)
	}
}

func TestCancelStopsTheWholeGroup(t *testing.T) {
	t.Parallel()

	reader, writer := lineReader(t)
	sup := supervise(t, shStart("sleep 300 & echo $!; wait", writer), nil, nil)

	started := sup.next(Started)

	grandchild, err := strconv.Atoi(readLine(t, reader))
	if err != nil {
		t.Fatalf("parse grandchild pid: %v", err)
	}

	sup.stop(started)
	testwait.Gone(t, grandchild)
}

func TestWatchErrorStopsTheGroupAndIsReturned(t *testing.T) {
	t.Parallel()

	changes := make(chan watch.Batch, 1)
	sup := supervise(t, shStart(sleepLong, nil), changes, nil)

	started := sup.next(Started)

	changes <- watch.Batch{Paths: nil, Err: errWatchGone}

	if stopped := sup.next(Stopped); stopped.PID != started.PID {
		t.Fatalf("stopped pid %d, want %d", stopped.PID, started.PID)
	}

	err := sup.result()
	if !errors.Is(err, errWatchGone) {
		t.Fatalf("run returned %v, want %v", err, errWatchGone)
	}

	testwait.Gone(t, started.PID)
}

func TestAChangeStreamEndingBeforeTheContextStopsTheGroupWithoutError(t *testing.T) {
	t.Parallel()

	changes := make(chan watch.Batch)
	sup := supervise(t, shStart(sleepLong, nil), changes, nil)

	started := sup.next(Started)

	close(changes)

	if stopped := sup.next(Stopped); stopped.PID != started.PID {
		t.Fatalf("stopped pid %d, want %d", stopped.PID, started.PID)
	}

	err := sup.result()
	if err != nil {
		t.Fatalf("run returned %v, want nil once watching ends", err)
	}

	testwait.Gone(t, started.PID)
}

func TestStartErrorIsReturned(t *testing.T) {
	t.Parallel()

	start := func(context.Context, io.Writer) (*procgroup.Group, error) { return nil, errNoPHP }

	sup := supervise(t, start, nil, nil)

	if stopped := sup.next(Stopped); stopped.PID != 0 {
		t.Fatalf("stopped pid %d, want none", stopped.PID)
	}

	err := sup.result()
	if !errors.Is(err, errNoPHP) {
		t.Fatalf("run returned %v, want %v", err, errNoPHP)
	}
}

func TestRunRejectsMissingStart(t *testing.T) {
	t.Parallel()

	err := Run(t.Context(), Process{
		Name:     testName,
		Start:    nil,
		Stderr:   nil,
		Changes:  nil,
		OnChange: nil,
		Restarts: nil,
		Grace:    0,
		Events:   nil,
	}, clocktest.New(time.Time{}))
	if !errors.Is(err, errNoStart) {
		t.Fatalf("run returned %v, want %v", err, errNoStart)
	}
}

func kill(t *testing.T, pid int) {
	t.Helper()

	err := syscall.Kill(pid, syscall.SIGKILL)
	if err != nil {
		t.Fatalf("kill %d: %v", pid, err)
	}
}
