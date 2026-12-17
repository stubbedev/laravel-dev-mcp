//go:build unix

package reaper

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"testing"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/procgroup"
	"github.com/stubbedev/laraveld/internal/procgroup/procstate"
	"github.com/stubbedev/laraveld/internal/testwait"
)

const helperArg = "reap-helper"

var (
	errLaunch = errors.New("no executable")
	errBroken = errors.New("broken pipe")
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == helperArg {
		err := Reap(os.Stdin, System{}, clock.System{})
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)

			os.Exit(1)
		}

		os.Exit(0)
	}

	m.Run()
}

type fakePipe struct {
	mu       sync.Mutex
	written  bytes.Buffer
	writeErr error
	closed   bool
}

func (p *fakePipe) Write(line []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.writeErr != nil {
		return 0, p.writeErr
	}

	n, err := p.written.Write(line)
	if err != nil {
		return n, fmt.Errorf("buffer %q: %w", line, err)
	}

	return n, nil
}

func (p *fakePipe) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.closed = true

	return nil
}

func (p *fakePipe) text() string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.written.String()
}

type fakeLauncher struct {
	pipe     *fakePipe
	err      error
	launches int
}

func newFakeLauncher() *fakeLauncher {
	return &fakeLauncher{pipe: new(fakePipe), err: nil, launches: 0}
}

func (l *fakeLauncher) launch() (io.WriteCloser, error) {
	l.launches++

	if l.err != nil {
		return nil, l.err
	}

	return l.pipe, nil
}

func ownGroup(t *testing.T) Group {
	t.Helper()

	group, live, err := Identify(os.Getpid())
	if err != nil || !live {
		t.Fatalf("Identify(own pid) = %v, %v, %v; want live", group, live, err)
	}

	return group
}

func startGroup(t *testing.T, argv ...string) *procgroup.Group {
	t.Helper()

	group, err := procgroup.Start(procgroup.Spec{Argv: argv, Dir: "", Env: nil, Stdout: nil, Stderr: nil})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		err := group.Kill()
		if err != nil {
			t.Errorf("kill %q: %v", argv, err)
		}

		<-group.Done()
	})

	return group
}

func TestGuardLaunchesOnceAndRecordsWatchedAndReleasedGroups(t *testing.T) {
	t.Parallel()

	launcher := newFakeLauncher()
	guard := NewGuard(launcher.launch)
	own := ownGroup(t)

	for range 2 {
		err := guard.Ready()
		if err != nil {
			t.Fatal(err)
		}
	}

	err := guard.Watch(own.PGID)
	if err != nil {
		t.Fatal(err)
	}

	guard.Release(own.PGID)

	if launcher.launches != 1 {
		t.Errorf("launched %d times, want once", launcher.launches)
	}

	if got, want := launcher.pipe.text(), watchLine(own)+releaseLine(own.PGID); got != want {
		t.Errorf("wrote %q, want %q", got, want)
	}

	err = guard.Close()
	if err != nil || !launcher.pipe.closed {
		t.Fatalf("Close = %v, closed %v; want the pipe closed", err, launcher.pipe.closed)
	}

	err = guard.Watch(own.PGID)
	if !errors.Is(err, errClosed) {
		t.Fatalf("Watch after Close = %v, want %v", err, errClosed)
	}
}

func TestGuardFailsEveryCallOnceItCannotLaunch(t *testing.T) {
	t.Parallel()

	launcher := newFakeLauncher()
	launcher.err = errLaunch
	guard := NewGuard(launcher.launch)

	for _, call := range []func() error{guard.Ready, func() error { return guard.Watch(os.Getpid()) }} {
		err := call()
		if !errors.Is(err, errLaunch) {
			t.Fatalf("got %v, want %v", err, errLaunch)
		}
	}

	if launcher.launches != 1 {
		t.Errorf("launched %d times, want once", launcher.launches)
	}
}

func TestGuardFailsEveryCallOnceTheWatchdogIsGone(t *testing.T) {
	t.Parallel()

	launcher := newFakeLauncher()
	launcher.pipe.writeErr = errBroken
	guard := NewGuard(launcher.launch)

	guard.Release(os.Getpid())

	err := guard.Ready()
	if err != nil {
		t.Fatal(err)
	}

	guard.Release(os.Getpid())

	for range 2 {
		err = guard.Watch(os.Getpid())
		if !errors.Is(err, errBroken) {
			t.Fatalf("Watch = %v, want %v", err, errBroken)
		}
	}
}

func TestGuardDoesNotRecordAGroupWhoseLeaderExited(t *testing.T) {
	t.Parallel()

	launcher := newFakeLauncher()
	guard := NewGuard(launcher.launch)
	exited := testwait.StartUnreaped(t, 0)
	testwait.Gone(t, exited)

	err := guard.Watch(exited)
	if err != nil {
		t.Fatal(err)
	}

	if got := launcher.pipe.text(); got != "" {
		t.Fatalf("wrote %q for an exited leader", got)
	}
}

func TestSystemOwnsARunningLeaderOnlyWithItsStartTime(t *testing.T) {
	t.Parallel()

	own := ownGroup(t)

	for group, want := range map[Group]bool{
		own:                                      true,
		{PGID: own.PGID, Leader: own.Leader + 1}: false,
		{PGID: procstate.UnusedPID, Leader: own.Leader}: false,
	} {
		got, err := System{}.Owned(group)
		if err != nil || got != want {
			t.Errorf("Owned(%v) = %v, %v; want %v", group, got, err, want)
		}
	}
}

func TestSystemOwnsAGroupWhoseLeaderExitedWhileAMemberRuns(t *testing.T) {
	t.Parallel()

	group := startGroup(t, "sh", "-c", "sleep 300 & exit 0")
	recorded := Group{PGID: group.PID(), Leader: 0}

	testwait.Closed(t, group.Done())

	owned, err := System{}.Owned(recorded)
	if err != nil || !owned {
		t.Fatalf("Owned(%v) = %v, %v; want true", recorded, owned, err)
	}
}

func TestSpawnedWatchdogStopsTheRecordedGroupOnceItsPipeCloses(t *testing.T) {
	t.Parallel()

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	guard := NewGuard(func() (io.WriteCloser, error) {
		return Spawn([]string{executable, helperArg}, os.Stderr)
	})
	group := startGroup(t, "sleep", "300")

	err = guard.Watch(group.PID())
	if err != nil {
		t.Fatal(err)
	}

	err = guard.Close()
	if err != nil {
		t.Fatal(err)
	}

	testwait.Closed(t, group.Done())

	if code := group.ExitCode(); code != 128+int(syscall.SIGTERM) {
		t.Fatalf("exit code %d, want terminated", code)
	}
}
