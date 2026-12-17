//go:build unix

package procgroup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/testwait"
)

const (
	stopGrace  = 200 * time.Millisecond
	stopMargin = 5 * time.Second
	longSleep  = "300"
	trueCmd    = "true"
)

func argvSpec(argv ...string) Spec {
	return Spec{Argv: argv, Dir: "", Env: nil, Stdout: nil, Stderr: nil}
}

func startSpec(t *testing.T, spec Spec) *Group {
	t.Helper()

	group, err := Start(spec)
	if err != nil {
		t.Fatalf("start %q: %v", spec.Argv, err)
	}

	t.Cleanup(func() {
		stopErr := group.Stop(t.Context(), 0)
		if stopErr != nil {
			t.Errorf("cleanup stop %q: %v", spec.Argv, stopErr)
		}
	})

	return group
}

func startReporting(t *testing.T, script string) (*Group, int) {
	t.Helper()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}

	t.Cleanup(func() { _ = reader.Close() })

	spec := argvSpec("sh", "-c", script)
	spec.Stdout = writer
	group := startSpec(t, spec)

	closeErr := writer.Close()
	if closeErr != nil {
		t.Fatalf("close pipe writer: %v", closeErr)
	}

	deadlineErr := reader.SetReadDeadline(time.Now().Add(testwait.Timeout))
	if deadlineErr != nil {
		t.Fatalf("set read deadline: %v", deadlineErr)
	}

	line, err := bufio.NewReader(reader).ReadString('\n')
	if err != nil {
		t.Fatalf("read reported line of %q: %v", script, err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("parse pid from %q: %v", line, err)
	}

	return group, pid
}

func stopWithin(ctx context.Context, t *testing.T, group *Group, grace time.Duration) time.Duration {
	t.Helper()

	began := time.Now()
	stopped := make(chan error, 1)

	go func() { stopped <- group.Stop(ctx, grace) }()

	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("stop %q: %v", group.argv, err)
		}
	case <-time.After(grace + stopMargin):
		t.Fatalf("stop %q did not return within %v", group.argv, grace+stopMargin)
	}

	return time.Since(began)
}

func TestStartRejectsEmptyArgv(t *testing.T) {
	t.Parallel()

	_, err := Start(argvSpec())
	if !errors.Is(err, ErrEmptyArgv) {
		t.Fatalf("got %v, want %v", err, ErrEmptyArgv)
	}
}

func TestStartReportsUnknownProgram(t *testing.T) {
	t.Parallel()

	argv := []string{"procgroup-test-no-such-program"}

	_, err := Start(argvSpec(argv...))
	if err == nil || !strings.Contains(err.Error(), argv[0]) {
		t.Fatalf("got %v, want an error naming %q", err, argv[0])
	}
}

func TestStartAppliesDirEnvAndOutput(t *testing.T) {
	t.Parallel()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}

	var stdout, stderr bytes.Buffer

	group := startSpec(t, Spec{
		Argv:   []string{"sh", "-c", `pwd -P; printf '%s' "$PROCGROUP_TEST" >&2`},
		Dir:    dir,
		Env:    []string{"PROCGROUP_TEST=value"},
		Stdout: &stdout,
		Stderr: &stderr,
	})

	testwait.Closed(t, group.Done())

	waitErr := group.Err()
	if waitErr != nil {
		t.Fatalf("wait error: %v", waitErr)
	}

	if got := strings.TrimSpace(stdout.String()); got != dir {
		t.Fatalf("stdout %q, want %q", got, dir)
	}

	if got := stderr.String(); got != "value" {
		t.Fatalf("stderr %q, want %q", got, "value")
	}
}

func TestStopRemovesBackgroundGrandchild(t *testing.T) {
	t.Parallel()

	group, child := startReporting(t, "sleep "+longSleep+" & echo $!; wait")

	stopWithin(t.Context(), t, group, stopGrace)

	testwait.Gone(t, group.PID())
	testwait.Gone(t, child)
}

func TestStopKillsChildIgnoringTerm(t *testing.T) {
	t.Parallel()

	group, _ := startReporting(t, "trap '' TERM; echo $$; exec sleep "+longSleep)

	if elapsed := stopWithin(t.Context(), t, group, stopGrace); elapsed < stopGrace {
		t.Fatalf("stop returned after %v, before the %v grace period", elapsed, stopGrace)
	}

	if got, want := group.ExitCode(), signalExitBase+int(syscall.SIGKILL); got != want {
		t.Fatalf("exit code %d, want %d", got, want)
	}
}

func TestStopContextEndsGraceEarly(t *testing.T) {
	t.Parallel()

	group, _ := startReporting(t, "trap '' TERM; echo $$; exec sleep "+longSleep)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if elapsed := stopWithin(ctx, t, group, testwait.Timeout); elapsed >= testwait.Timeout {
		t.Fatalf("stop with a cancelled context took %v, the whole %v grace period", elapsed, testwait.Timeout)
	}
}

func TestStopRemovesChildOfExitedLeader(t *testing.T) {
	t.Parallel()

	group, child := startReporting(t, "sleep "+longSleep+" & echo $!")

	testwait.Closed(t, group.Done())

	if got := group.ExitCode(); got != 0 {
		t.Fatalf("exit code %d, want 0", got)
	}

	if !testwait.Alive(child) {
		t.Fatalf("child %d gone before stop", child)
	}

	stopWithin(t.Context(), t, group, stopGrace)

	testwait.Gone(t, child)
}

func TestStopTwiceAndRacingExit(t *testing.T) {
	t.Parallel()

	group := startSpec(t, argvSpec(trueCmd))

	const callers = 4

	var stoppers sync.WaitGroup

	errs := make(chan error, callers)

	for range callers {
		stoppers.Go(func() { errs <- group.Stop(t.Context(), stopGrace) })
	}

	finished := make(chan struct{})

	go func() {
		stoppers.Wait()
		close(finished)
	}()

	testwait.Closed(t, finished)
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
	}

	stopWithin(t.Context(), t, group, stopGrace)
}

func TestExitCodeReportsLeaderStatus(t *testing.T) {
	t.Parallel()

	group := startSpec(t, argvSpec("sh", "-c", "exit 3"))

	testwait.Closed(t, group.Done())

	if got := group.ExitCode(); got != 3 {
		t.Fatalf("exit code %d, want 3", got)
	}
}

func TestExitCodeReportsSignal(t *testing.T) {
	t.Parallel()

	group := startSpec(t, argvSpec("sleep", longSleep))

	err := group.Signal(syscall.SIGTERM)
	if err != nil {
		t.Fatalf("signal: %v", err)
	}

	testwait.Closed(t, group.Done())

	if got, want := group.ExitCode(), signalExitBase+int(syscall.SIGTERM); got != want {
		t.Fatalf("exit code %d, want %d", got, want)
	}
}

func TestSignalAfterGroupGoneReportsESRCH(t *testing.T) {
	t.Parallel()

	group := startSpec(t, argvSpec(trueCmd))

	stopWithin(t.Context(), t, group, stopGrace)

	err := group.Signal(syscall.SIGTERM)
	if !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("got %v, want ESRCH", err)
	}
}

//nolint:paralleltest // counts the process's goroutines, which parallel tests would change
func TestNoGoroutineRemainsAfterDone(t *testing.T) {
	before := runtime.NumGoroutine()

	group := startSpec(t, argvSpec(trueCmd))

	testwait.Closed(t, group.Done())

	testwait.Untilf(t, func() bool { return runtime.NumGoroutine() <= before },
		"no more goroutines than the %d before Start", before)
}

func startUnreapedMember(t *testing.T, pgid int) {
	t.Helper()

	path, err := exec.LookPath(trueCmd)
	if err != nil {
		t.Fatalf("look up %s: %v", trueCmd, err)
	}

	attr := new(syscall.SysProcAttr)
	attr.Setpgid = true
	attr.Pgid = pgid

	member, err := os.StartProcess(path, []string{trueCmd}, &os.ProcAttr{Dir: "", Env: nil, Files: nil, Sys: attr})
	if err != nil {
		t.Fatalf("start %s in process group %d: %v", trueCmd, pgid, err)
	}

	t.Cleanup(func() {
		_, waitErr := member.Wait()
		if waitErr != nil {
			t.Errorf("reap %s (pid %d): %v", trueCmd, member.Pid, waitErr)
		}
	})
}

func TestStopTreatsAGroupOfUnreapedMembersAsGone(t *testing.T) {
	t.Parallel()

	group := startSpec(t, argvSpec("sleep", longSleep))
	startUnreapedMember(t, group.PID())

	live, err := groupLive(group.PID())
	if err != nil || !live {
		t.Fatalf("groupLive(%d) = %v, %v with the leader running; want true", group.PID(), live, err)
	}

	err = group.Signal(syscall.SIGKILL)
	if err != nil {
		t.Fatalf("kill the leader: %v", err)
	}

	testwait.Closed(t, group.Done())
	testwait.Untilf(t, func() bool {
		live, liveErr := groupLive(group.PID())

		return liveErr == nil && !live
	}, "every member of process group %d has exited", group.PID())

	stopWithin(t.Context(), t, group, stopGrace)
}
