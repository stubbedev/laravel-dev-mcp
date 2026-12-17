//go:build unix

package procstate_test

import (
	"os"
	"syscall"
	"testing"

	"github.com/stubbedev/laraveld/internal/procgroup/procstate"
	"github.com/stubbedev/laraveld/internal/testwait"
)

const pidOfNoProcess = 1 << 30

func requireLive(t *testing.T, pid int) {
	t.Helper()

	live, err := procstate.Live(pid)
	if err != nil || !live {
		t.Fatalf("Live(%d) = %v, %v; want true", pid, live, err)
	}
}

func TestLiveSeesARunningProcessAndItsGroup(t *testing.T) {
	t.Parallel()

	requireLive(t, os.Getpid())
	requireLive(t, -syscall.Getpgrp())
}

func TestLiveCountsAZombieAndAGroupOfZombiesAsExited(t *testing.T) {
	t.Parallel()

	zombie := testwait.StartUnreaped(t, 0)

	testwait.Gone(t, zombie)
	testwait.Gone(t, -zombie)
}

func TestLiveOfNoProcessIsFalse(t *testing.T) {
	t.Parallel()

	for _, pid := range []int{pidOfNoProcess, -pidOfNoProcess} {
		live, err := procstate.Live(pid)
		if err != nil || live {
			t.Errorf("Live(%d) = %v, %v; want false", pid, live, err)
		}
	}
}

func TestStartedIsStableForALiveProcessAndAbsentOnceItExits(t *testing.T) {
	t.Parallel()

	start, live, err := procstate.Started(os.Getpid())
	if err != nil || !live {
		t.Fatalf("Started(own pid) = %v, %v, %v; want live", start, live, err)
	}

	again, _, err := procstate.Started(os.Getpid())
	if err != nil || again != start {
		t.Errorf("Started(own pid) again = %v, %v; want %v", again, err, start)
	}

	child := testwait.StartUnreaped(t, 0)
	testwait.Gone(t, child)

	for _, pid := range []int{child, pidOfNoProcess} {
		_, live, err = procstate.Started(pid)
		if err != nil || live {
			t.Errorf("Started(%d) = %v, %v; want not live", pid, live, err)
		}
	}
}
