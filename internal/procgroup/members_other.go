//go:build unix && !linux && !darwin

package procgroup

import (
	"errors"
	"fmt"
	"runtime"
)

var errNoMemberList = errors.New("procgroup: cannot list a process group's members")

func groupLive(pgid int) (bool, error) {
	return false, fmt.Errorf("%w %d on %s", errNoMemberList, pgid, runtime.GOOS)
}
