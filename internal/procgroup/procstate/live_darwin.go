package procstate

import (
	"fmt"

	"golang.org/x/sys/unix"
)

const stateZombie = 5

func groupLive(pgid int) (bool, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false, fmt.Errorf("list the members of process group %d: %w", pgid, err)
	}

	if anyLive(procs) {
		desc := ""
		for _, proc := range procs {
			desc += fmt.Sprintf(" pid=%d stat=%d flag=%#x ppid=%d pgid=%d comm=%s;", proc.Proc.P_pid, proc.Proc.P_stat, proc.Proc.P_flag, proc.Eproc.Ppid, proc.Eproc.Pgid, unix.ByteSliceToString(proc.Proc.P_comm[:]))
		}
		return true, fmt.Errorf("DEBUG members:%s", desc)
	}
	return false, nil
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
		if proc.Proc.P_stat != stateZombie {
			return true
		}
	}

	return false
}
