//go:build unix

// Package procstate tells whether a process or a process group has exited,
// counting a zombie, a process that exited but is not yet reaped, and a process the kernel is tearing down as exited.
package procstate

// UnusedPID is above the pid range of every system laraveld runs on, so no
// process ever answers to it.
const UnusedPID = 1 << 30

// StartTime is when a process started, in the system's own unit: the same
// for one process, and different for a later process that reuses its pid.
type StartTime uint64

// Started reports when the process pid started, and false when no process
// that has not exited answers to pid.
func Started(pid int) (StartTime, bool, error) {
	return processStarted(pid)
}

// Live reports whether a process that has not exited answers to pid, which
// names the process group -pid when negative, as for kill(2).
func Live(pid int) (bool, error) {
	if pid < 0 {
		return groupLive(-pid)
	}

	return processLive(pid)
}
