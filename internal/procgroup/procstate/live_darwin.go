package procstate

import (
	"fmt"
	"slices"

	"golang.org/x/sys/unix"
)

const (
	stateZombie = 5
	flagExiting = 0x2000
	// microsPerSecond turns a start time's seconds into the microseconds
	// its fraction counts.
	microsPerSecond = 1_000_000
)

func groupLive(pgid int) (bool, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false, fmt.Errorf("list the members of process group %d: %w", pgid, err)
	}

	return anyLive(procs), nil
}

func processLive(pid int) (bool, error) {
	_, live, err := processStarted(pid)

	return live, err
}

func processStarted(pid int) (StartTime, bool, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return 0, false, fmt.Errorf("look up process %d: %w", pid, err)
	}

	for _, proc := range procs {
		if live(proc) {
			started := proc.Proc.P_starttime

			return StartTime(started.Sec*microsPerSecond + int64(started.Usec)), true, nil
		}
	}

	return 0, false, nil
}

func anyLive(procs []unix.KinfoProc) bool {
	return slices.ContainsFunc(procs, live)
}

func live(proc unix.KinfoProc) bool {
	return proc.Proc.P_stat != stateZombie && proc.Proc.P_flag&flagExiting == 0
}
