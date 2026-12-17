//go:build unix

// Package procgroup starts a command as the leader of its own process group and
// stops the whole group: the leader, its children and every descendant that
// stayed in the group.
package procgroup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/stubbedev/laraveld/internal/procgroup/procstate"
)

const (
	signalExitBase = 128
	unknownExit    = -1
	outputDrain    = 500 * time.Millisecond
)

// ErrEmptyArgv is returned by Start when Spec.Argv has no program.
var ErrEmptyArgv = errors.New("procgroup: empty argv")

// Spec describes the command Start runs.
type Spec struct {
	Argv   []string
	Dir    string
	Env    []string
	Stdout io.Writer
	Stderr io.Writer
}

// Group is a started command leading its own process group.
type Group struct {
	argv     []string
	pid      int
	done     chan struct{}
	exitCode int
	waitErr  error
	stopOnce sync.Once
	stopErr  error
}

// Start runs spec.Argv as the leader of a new process group in the current
// session. Argv[0] is resolved through PATH. Env is the complete environment
// (nil inherits the current one), and nil Stdout or Stderr discards that
// stream.
func Start(spec Spec) (*Group, error) {
	if len(spec.Argv) == 0 {
		return nil, ErrEmptyArgv
	}

	//nolint:gosec,noctx // argv is the caller's by design; Stop ends the whole group, a context would not
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.Stdout = spec.Stdout
	cmd.Stderr = spec.Stderr
	cmd.WaitDelay = outputDrain
	cmd.SysProcAttr = new(syscall.SysProcAttr)
	cmd.SysProcAttr.Setpgid = true

	err := cmd.Start()
	if err != nil {
		return nil, fmt.Errorf("start %q: %w", spec.Argv, err)
	}

	group := &Group{
		argv:     spec.Argv,
		pid:      cmd.Process.Pid,
		done:     make(chan struct{}),
		exitCode: unknownExit,
		waitErr:  nil,
		stopOnce: sync.Once{},
		stopErr:  nil,
	}

	go group.wait(cmd)

	return group, nil
}

// PID returns the leader's process ID, which is also the process group ID.
func (g *Group) PID() int {
	return g.pid
}

// Done returns a channel closed once the leader has exited and been reaped.
func (g *Group) Done() <-chan struct{} {
	return g.done
}

// ExitCode blocks until Done is closed and returns the leader's exit status:
// its exit code, 128+signal when a signal ended it, or -1 when it could not be
// waited for (see Err).
func (g *Group) ExitCode() int {
	<-g.done

	return g.exitCode
}

// Err blocks until Done is closed and returns what went wrong while waiting
// for the leader other than a non-zero exit: an output writer failing, or
// output cut off because a descendant still held it open after the leader
// exited (exec.ErrWaitDelay).
func (g *Group) Err() error {
	<-g.done

	return g.waitErr
}

// Signal sends sig to every process in the group.
func (g *Group) Signal(sig syscall.Signal) error {
	err := syscall.Kill(-g.pid, sig)
	if err != nil {
		return fmt.Errorf("%q: %w", g.argv, signalError(g.pid, sig, err))
	}

	return nil
}

// Stop sends SIGTERM to the group, waits for the leader until grace elapses or
// ctx ends, then sends SIGKILL to the group and waits for the leader. The
// SIGKILL is sent even when the leader has already exited, so descendants that
// outlived it are removed. Stop returns nil once the group is gone, which a
// group whose members have all exited but are not yet reaped is; calling it
// again, concurrently or after the leader exited by itself, is safe and
// returns the first call's result.
func (g *Group) Stop(ctx context.Context, grace time.Duration) error {
	g.stopOnce.Do(func() {
		g.stopErr = g.terminate(ctx, grace)
	})

	return g.stopErr
}

// Kill sends SIGKILL to every process in the group. A group that is gone,
// including one whose members have all exited but are not yet reaped, is not
// an error.
func (g *Group) Kill() error {
	return g.signalLive(syscall.SIGKILL)
}

func (g *Group) terminate(ctx context.Context, grace time.Duration) error {
	termErr := g.signalLive(syscall.SIGTERM)

	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-g.done:
	case <-timer.C:
	case <-ctx.Done():
	}

	killErr := g.Kill()
	if killErr != nil {
		return errors.Join(termErr, killErr)
	}

	<-g.done

	return termErr
}

func (g *Group) signalLive(sig syscall.Signal) error {
	err := SignalLive(g.pid, sig)
	if err != nil {
		return fmt.Errorf("stop %q: %w", g.argv, err)
	}

	return nil
}

// SignalLive sends sig to every process in the process group pgid. A group
// that is gone, including one whose members have all exited but are not yet
// reaped, is not an error.
func SignalLive(pgid int, sig syscall.Signal) error {
	err := syscall.Kill(-pgid, sig)

	switch {
	case err == nil, errors.Is(err, syscall.ESRCH):
		return nil
	case errors.Is(err, syscall.EPERM):
		return unlessAllExited(pgid, signalError(pgid, sig, err))
	default:
		return signalError(pgid, sig, err)
	}
}

func signalError(pgid int, sig syscall.Signal, err error) error {
	return fmt.Errorf("send %v to process group %d: %w", sig, pgid, err)
}

func unlessAllExited(pgid int, signalErr error) error {
	live, err := procstate.Live(-pgid)
	if err != nil {
		return errors.Join(signalErr, err)
	}

	if live {
		return signalErr
	}

	return nil
}

func (g *Group) wait(cmd *exec.Cmd) {
	defer close(g.done)

	err := cmd.Wait()
	if cmd.ProcessState != nil {
		g.exitCode = exitCode(cmd.ProcessState)
	}

	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		g.waitErr = fmt.Errorf("wait for %q (pid %d): %w", g.argv, g.pid, err)
	}
}

func exitCode(state *os.ProcessState) int {
	status, ok := state.Sys().(syscall.WaitStatus)
	if ok && status.Signaled() {
		return signalExitBase + int(status.Signal())
	}

	return state.ExitCode()
}
