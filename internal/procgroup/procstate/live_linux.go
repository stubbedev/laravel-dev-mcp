package procstate

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	procDir      = "/proc"
	statFile     = "stat"
	stateZombie  = "Z"
	stateDead    = "X"
	statPgrpSlot = 2
	// statStartSlot is the field of the start time, in clock ticks since
	// boot, counted from the state field after the command name.
	statStartSlot = 19
)

var errMalformedStat = errors.New("procstate: malformed /proc stat")

type procStat struct {
	state string
	pgrp  int
	start StartTime
}

func (s procStat) exited() bool {
	return s.state == stateZombie || s.state == stateDead
}

func groupLive(pgid int) (bool, error) {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return false, fmt.Errorf("list the processes in %s: %w", procDir, err)
	}

	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}

		stat, err := readStat(pid)
		if gone(err) {
			continue
		}

		if err != nil {
			return false, err
		}

		if stat.pgrp == pgid && !stat.exited() {
			return true, nil
		}
	}

	return false, nil
}

func processLive(pid int) (bool, error) {
	_, live, err := processStarted(pid)

	return live, err
}

func processStarted(pid int) (StartTime, bool, error) {
	stat, err := readStat(pid)
	if gone(err) {
		return 0, false, nil
	}

	if err != nil {
		return 0, false, err
	}

	return stat.start, !stat.exited(), nil
}

func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

func readStat(pid int) (procStat, error) {
	path := filepath.Join(procDir, strconv.Itoa(pid), statFile)

	raw, err := os.ReadFile(path) //nolint:gosec // G304: a /proc file named by a pid
	if err != nil {
		return procStat{}, fmt.Errorf("read %s: %w", path, err)
	}

	stat, err := parseStat(string(raw))
	if err != nil {
		return procStat{}, fmt.Errorf("%s: %w", path, err)
	}

	return stat, nil
}

func parseStat(raw string) (procStat, error) {
	_, afterName, ok := strings.CutLast(raw, ")")
	if !ok {
		return procStat{}, fmt.Errorf("%w: no end of the command name in %q", errMalformedStat, raw)
	}

	fields := strings.Fields(afterName)
	if len(fields) <= statStartSlot {
		return procStat{}, fmt.Errorf("%w: too few fields in %q", errMalformedStat, raw)
	}

	pgrp, err := strconv.Atoi(fields[statPgrpSlot])
	if err != nil {
		return procStat{}, fmt.Errorf("%w: process group %q: %w", errMalformedStat, fields[statPgrpSlot], err)
	}

	start, err := strconv.ParseUint(fields[statStartSlot], 10, 64)
	if err != nil {
		return procStat{}, fmt.Errorf("%w: start time %q: %w", errMalformedStat, fields[statStartSlot], err)
	}

	return procStat{state: fields[0], pgrp: pgrp, start: StartTime(start)}, nil
}
