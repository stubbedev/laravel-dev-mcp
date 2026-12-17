//go:build unix

package reaper

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"syscall"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
)

const (
	grace     = 5 * time.Second
	pollEvery = 50 * time.Millisecond
)

// Processes is what the watchdog asks of the system about the groups it
// stops.
type Processes interface {
	// Owned reports whether group still has a member that has not exited and
	// is the group recorded, not a later one that reuses its ID.
	Owned(group Group) (bool, error)
	// Signal sends sig to every process in the group pgid; a group that is
	// gone is not an error.
	Signal(pgid int, sig syscall.Signal) error
}

// Reap records the groups the lines of in watch and release until in ends,
// then sends SIGTERM to every group still recorded that procs says is owned,
// waits up to five seconds for them to go and sends SIGKILL to what is left.
// A malformed line or a failed read is reported once the groups are stopped.
func Reap(in io.Reader, procs Processes, clk clock.Clock) error {
	groups := recorded{}

	var errs []error

	scanner := bufio.NewScanner(in)
	for scanner.Scan() {
		err := groups.apply(scanner.Text())
		if err != nil {
			errs = append(errs, err)
		}
	}

	err := scanner.Err()
	if err != nil {
		errs = append(errs, fmt.Errorf("read the process groups to reap: %w", err))
	}

	return errors.Join(append(errs, stop(groups.sorted(), procs, clk))...)
}

func stop(groups []Group, procs Processes, clk clock.Clock) error {
	if len(groups) == 0 {
		return nil
	}

	termErr := signalOwned(groups, syscall.SIGTERM, procs)

	left, waitErr := awaitGone(groups, procs, clk)

	return errors.Join(termErr, waitErr, signalOwned(left, syscall.SIGKILL, procs))
}

func awaitGone(groups []Group, procs Processes, clk clock.Clock) ([]Group, error) {
	deadline, stopDeadline := clk.Timer(grace)
	defer stopDeadline()

	for {
		live, err := owned(groups, procs)
		if err != nil || len(live) == 0 {
			return live, err
		}

		groups = live

		tick, stopTick := clk.Timer(pollEvery)

		select {
		case <-tick:
		case <-deadline:
			stopTick()

			return groups, nil
		}
	}
}

func owned(groups []Group, procs Processes) ([]Group, error) {
	live := make([]Group, 0, len(groups))

	for _, group := range groups {
		ok, err := isOwned(group, procs)
		if err != nil {
			return groups, err
		}

		if ok {
			live = append(live, group)
		}
	}

	return live, nil
}

func signalOwned(groups []Group, sig syscall.Signal, procs Processes) error {
	var errs []error

	for _, group := range groups {
		owned, err := isOwned(group, procs)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if !owned {
			continue
		}

		err = procs.Signal(group.PGID, sig)
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func isOwned(group Group, procs Processes) (bool, error) {
	ok, err := procs.Owned(group)
	if err != nil {
		return false, fmt.Errorf("tell whether process group %d is still laraveld's: %w", group.PGID, err)
	}

	return ok, nil
}
