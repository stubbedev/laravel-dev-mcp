package procstate

import (
	"fmt"

	"golang.org/x/sys/unix"
)

const (
	stateZombie = 5
	flagExiting = 0x2000
)

func groupLive(pgid int) (bool, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false, fmt.Errorf("list the members of process group %d: %w", pgid, err)
	}

	return anyLive(procs), nil
}

func processLive(pid int) (bool, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return false, fmt.Errorf("look up process %d: %w", pid, err)
	}

	return anyLive(procs), nil
}

func anyLive(procs []unix.KinfoProc) bool {
	for _, proc := range procs {
		if proc.Proc.P_stat != stateZombie && proc.Proc.P_flag&flagExiting == 0 {
			return true
		}
	}

	return false
}
