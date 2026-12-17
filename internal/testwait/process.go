//go:build unix

package testwait

import (
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/stubbedev/laraveld/internal/procgroup/procstate"
)

// Alive reports whether a process that has not exited answers to pid, the
// process group -pid when negative; a zombie, which a container's init may
// never reap, has exited.
func Alive(tb testing.TB, pid int) bool {
	tb.Helper()

	live, err := procstate.Live(pid)
	if err != nil {
		tb.Fatalf("tell whether pid %d is alive: %v", pid, err)
	}

	return live
}

// Gone waits until no process that has not exited answers to pid.
func Gone(tb testing.TB, pid int) {
	tb.Helper()

	Untilf(tb, func() bool { return !Alive(tb, pid) }, "pid %d exits", pid)
}

// StartUnreaped starts a process that exits at once in the process group
// pgid, 0 for a new group it leads, and reaps it only when the test ends, so
// it stays a zombie until then; it returns its pid.
func StartUnreaped(tb testing.TB, pgid int) int {
	tb.Helper()

	const program = "true"

	path, err := exec.LookPath(program)
	if err != nil {
		tb.Fatalf("look up %s: %v", program, err)
	}

	attr := new(syscall.SysProcAttr)
	attr.Setpgid = true
	attr.Pgid = pgid

	process, err := os.StartProcess(path, []string{program}, &os.ProcAttr{Dir: "", Env: nil, Files: nil, Sys: attr})
	if err != nil {
		tb.Fatalf("start %s in process group %d: %v", program, pgid, err)
	}

	tb.Cleanup(func() {
		_, waitErr := process.Wait()
		if waitErr != nil {
			tb.Errorf("reap %s (pid %d): %v", program, process.Pid, waitErr)
		}
	})

	return process.Pid
}
