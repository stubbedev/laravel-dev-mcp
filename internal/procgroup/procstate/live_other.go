//go:build unix && !linux && !darwin

package procstate

import (
	"errors"
	"fmt"
	"runtime"
)

var errUnsupported = errors.New("procstate: cannot read process states")

func groupLive(pgid int) (bool, error) {
	return false, fmt.Errorf("%w for process group %d on %s", errUnsupported, pgid, runtime.GOOS)
}

func processLive(pid int) (bool, error) {
	_, live, err := processStarted(pid)

	return live, err
}

func processStarted(pid int) (StartTime, bool, error) {
	return 0, false, fmt.Errorf("%w for process %d on %s", errUnsupported, pid, runtime.GOOS)
}
