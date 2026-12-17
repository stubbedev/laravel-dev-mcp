package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/stubbedev/laraveld/internal/testwait"
	"github.com/stubbedev/laraveld/version"
)

const (
	trappedTerm = "term"
	longGrace   = "--" + graceFlag + "=1m"
)

//nolint:gochecknoglobals // the laraveld binary is built once per test binary and removed by TestMain
var built struct {
	once sync.Once
	dir  string
	path string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()

	if built.dir != "" {
		err := os.RemoveAll(built.dir)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "remove the built %s: %v\n", version.Name, err)
			code = max(code, exitFailure)
		}
	}

	os.Exit(code)
}

func laraveldBinary(t *testing.T) string {
	t.Helper()

	built.once.Do(func() {
		//nolint:usetesting // outlives every test; TestMain removes it
		built.dir, built.err = os.MkdirTemp("", version.Name)
		if built.err != nil {
			return
		}

		built.path = filepath.Join(built.dir, version.Name)

		module, err := exec.CommandContext(context.Background(), "go", "list", "-m").Output()
		if err != nil {
			built.err = fmt.Errorf("go list -m: %w", err)

			return
		}

		//nolint:gosec // G204: builds this module's own main package
		out, err := exec.CommandContext(context.Background(), "go", "build", "-o", built.path,
			strings.TrimSpace(string(module))).CombinedOutput()
		if err != nil {
			built.err = fmt.Errorf("go build %s: %w: %s", version.Name, err, out)
		}
	})

	if built.err != nil {
		t.Fatal(built.err)
	}

	return built.path
}

// startBinary runs the built laraveld with args as a subprocess under
// environ; stopping the run sends it SIGTERM.
func startBinary(t *testing.T, environ map[string]string, args ...string) (*liveRun, *os.Process) {
	t.Helper()

	binary := laraveldBinary(t)
	started := make(chan *os.Process, 1)

	live := startLive(t, environ, func(ctx context.Context, process host) int {
		cmd := exec.CommandContext(ctx, binary, args...) //nolint:gosec // G204: the built laraveld under test
		cmd.Env = process.environ()
		cmd.Stdout = process.stdout
		cmd.Stderr = process.stderr
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }

		err := cmd.Start()
		if err != nil {
			t.Errorf("start %s: %v", binary, err)
			close(started)

			return exitFailure
		}

		started <- cmd.Process

		err = cmd.Wait()

		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			t.Errorf("wait for %s: %v", binary, err)
		}

		return cmd.ProcessState.ExitCode()
	})

	process, ok := testwait.Receive(t, started)
	if !ok {
		t.Fatalf("%s did not start", binary)
	}

	return live, process
}

func sendSignal(t *testing.T, process *os.Process, sig os.Signal) {
	t.Helper()

	err := process.Signal(sig)
	if err != nil {
		t.Fatalf("send %v to %d: %v", sig, process.Pid, err)
	}
}

// pids parses a line of process IDs a child printed.
func pids(t *testing.T, fields []string) []int {
	t.Helper()

	out := make([]int, len(fields))

	for index, field := range fields {
		pid, err := strconv.Atoi(field)
		if err != nil {
			t.Fatalf("parse pid %q: %v", field, err)
		}

		out[index] = pid
	}

	return out
}

func requireGroupGone(t *testing.T, leader, grandchild int) {
	t.Helper()

	testwait.Gone(t, leader)
	testwait.Gone(t, grandchild)

	if testwait.Alive(-leader) {
		t.Fatalf("process group %d is still alive", leader)
	}
}

func TestMainFirstSignalStopsTheGroupAndExitsZero(t *testing.T) {
	t.Parallel()

	live, process := startBinary(t, map[string]string{pathVar: os.Getenv(pathVar)},
		"-C", watchedApp(t), runName, "--"+noWatchFlag, testGrace, "--",
		"sh", "-c", `sleep 300 & echo "$$ $!"; wait`)

	group := pids(t, strings.Fields(live.line()))

	sendSignal(t, process, syscall.SIGTERM)

	if exit := live.wait(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	requireGroupGone(t, group[0], group[1])
}

func TestMainSecondSignalKillsTheGroupAndExits130(t *testing.T) {
	t.Parallel()

	live, process := startBinary(t, map[string]string{pathVar: os.Getenv(pathVar)},
		"-C", watchedApp(t), runName, "--"+noWatchFlag, longGrace, "--",
		"sh", "-c", `trap "echo `+trappedTerm+`" TERM; (trap "" TERM; exec sleep 300) & echo "$$ $!"; `+
			`while :; do wait; done`)

	group := pids(t, strings.Fields(live.line()))

	sendSignal(t, process, os.Interrupt)

	if got := live.line(); got != trappedTerm {
		t.Fatalf("child printed %q after the first signal, want %q; stderr: %s", got, trappedTerm, live.stderr)
	}

	sendSignal(t, process, syscall.SIGTERM)

	if exit := live.wait(); exit != exitInterrupted {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitInterrupted, live.stderr)
	}

	requireGroupGone(t, group[0], group[1])
}
