//go:build unix

// Package procstate tells whether a process or a process group has exited,
// counting a zombie, a process that exited but is not yet reaped, and a process the kernel is tearing down as exited.
package procstate

// Live reports whether a process that has not exited answers to pid, which
// names the process group -pid when negative, as for kill(2).
func Live(pid int) (bool, error) {
	if pid < 0 {
		return groupLive(-pid)
	}

	return processLive(pid)
}
