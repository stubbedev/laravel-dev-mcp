package procgroup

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

	for _, proc := range procs {
		if proc.Proc.P_stat != stateZombie {
			return true, nil
		}
	}

	return false, nil
}
