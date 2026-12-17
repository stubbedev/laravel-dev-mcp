package cli

import (
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/stubbedev/laraveld/internal/testwait"
)

var (
	errNoReaper   = errors.New("no reaper")
	errReaperGone = errors.New("reaper gone")
)

type fakeGuard struct {
	mu       sync.Mutex
	readyErr error
	watchErr error
	watched  []int
	released []int
}

func newFakeGuard() *fakeGuard {
	return &fakeGuard{mu: sync.Mutex{}, readyErr: nil, watchErr: nil, watched: nil, released: nil}
}

func (g *fakeGuard) Ready() error { return g.readyErr }

func (g *fakeGuard) Watch(pgid int) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.watched = append(g.watched, pgid)

	return g.watchErr
}

func (g *fakeGuard) Release(pgid int) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.released = append(g.released, pgid)
}

func (*fakeGuard) Close() error { return nil }

func (g *fakeGuard) watchedGroups() []int {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.watched)
}

func (g *fakeGuard) releasedGroups() []int {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.released)
}

func newGroupSet() *groupSet {
	return newGuardedGroupSet(newFakeGuard())
}

func sleepArgv() []string {
	return []string{"sh", "-c", "exec sleep 300"}
}

func startGuarded(t *testing.T, guard *fakeGuard, argv []string) error {
	t.Helper()

	spec := childSpec(&Env{
		process: testHost(t, false, nil, nil), dir: "", envName: "", json: false, plain: false,
		quiet: false,
	}, t.TempDir(), argv, nil)

	group, err := newGuardedGroupSet(guard).start(spec)
	if err == nil {
		t.Cleanup(func() {
			killErr := group.Kill()
			if killErr != nil {
				t.Errorf("kill %q: %v", argv, killErr)
			}

			<-group.Done()
		})
	}

	return err
}

func TestGroupSetWatchesEveryGroupAndReleasesItOnceReaped(t *testing.T) {
	t.Parallel()

	guard := newFakeGuard()

	err := startGuarded(t, guard, []string{"true"})
	if err != nil {
		t.Fatal(err)
	}

	watched := guard.watchedGroups()
	if len(watched) != 1 {
		t.Fatalf("watched %v, want one group", watched)
	}

	testwait.Untilf(t, func() bool {
		return slices.Equal(guard.releasedGroups(), watched)
	}, "group %v is released", watched)
}

func TestGroupSetStartsNothingWithoutAReaper(t *testing.T) {
	t.Parallel()

	guard := newFakeGuard()
	guard.readyErr = errNoReaper

	err := startGuarded(t, guard, sleepArgv())
	if !errors.Is(err, errNoReaper) {
		t.Fatalf("start = %v, want %v", err, errNoReaper)
	}

	if watched := guard.watchedGroups(); len(watched) != 0 {
		t.Fatalf("started %v without a reaper", watched)
	}
}

func TestGroupSetKillsAGroupTheReaperCannotRecord(t *testing.T) {
	t.Parallel()

	guard := newFakeGuard()
	guard.watchErr = errReaperGone

	err := startGuarded(t, guard, sleepArgv())
	if !errors.Is(err, errReaperGone) {
		t.Fatalf("start = %v, want %v", err, errReaperGone)
	}

	watched := guard.watchedGroups()
	if len(watched) != 1 {
		t.Fatalf("watched %v, want one group", watched)
	}

	testwait.Gone(t, -watched[0])
}

func TestMainKilledStillStopsTheGroup(t *testing.T) {
	t.Parallel()

	live, process := startBinary(t, map[string]string{pathVar: os.Getenv(pathVar)},
		"-C", watchedApp(t), runName, "--"+noWatchFlag, testGrace, "--",
		"sh", "-c", `sleep 300 & echo "$$ $!"; wait`)

	group := pids(t, strings.Fields(live.line()))

	sendSignal(t, process, syscall.SIGKILL)
	live.wait()

	requireGroupGone(t, group[0], group[1])
}
