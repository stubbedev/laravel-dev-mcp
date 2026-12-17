//go:build unix

package reaper

import (
	"fmt"
	"syscall"

	"github.com/stubbedev/laraveld/internal/procgroup"
	"github.com/stubbedev/laraveld/internal/procgroup/procstate"
)

// System is Processes on the running system.
type System struct{}

// Owned holds while group's leader runs with the recorded start time, or,
// once the leader has exited, while any member of the group runs: the system
// does not hand out an ID still naming a process group, so a group whose
// leader is gone is still the one recorded.
func (System) Owned(group Group) (bool, error) {
	current, live, err := Identify(group.PGID)
	if err != nil {
		return false, err
	}

	if live {
		return current == group, nil
	}

	live, err = procstate.Live(-group.PGID)
	if err != nil {
		return false, fmt.Errorf("tell whether process group %d runs: %w", group.PGID, err)
	}

	return live, nil
}

// Signal sends sig to the process group pgid.
func (System) Signal(pgid int, sig syscall.Signal) error {
	err := procgroup.SignalLive(pgid, sig)
	if err != nil {
		return fmt.Errorf("stop a process group laraveld left: %w", err)
	}

	return nil
}

// Identify is the group led by pgid as the watchdog records it, and false when
// its leader has already exited.
func Identify(pgid int) (Group, bool, error) {
	start, live, err := procstate.Started(pgid)
	if err != nil {
		return Group{}, false, fmt.Errorf("read when process group leader %d started: %w", pgid, err)
	}

	return Group{PGID: pgid, Leader: start}, live, nil
}
