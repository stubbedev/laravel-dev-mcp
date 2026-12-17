//go:build unix

package reaper

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/clock/clocktest"
	"github.com/stubbedev/laraveld/internal/testwait"
)

var errOwnership = errors.New("cannot read the process table")

type sent struct {
	pgid int
	sig  syscall.Signal
}

type fakeProcesses struct {
	mu         sync.Mutex
	live       map[int]bool
	ignoreTerm map[int]bool
	ownedErr   error
	sent       []sent
}

func newFakeProcesses(live ...int) *fakeProcesses {
	procs := &fakeProcesses{
		mu: sync.Mutex{}, live: map[int]bool{}, ignoreTerm: map[int]bool{}, ownedErr: nil, sent: nil,
	}

	for _, pgid := range live {
		procs.live[pgid] = true
	}

	return procs
}

func (f *fakeProcesses) Owned(group Group) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.live[group.PGID], f.ownedErr
}

func (f *fakeProcesses) Signal(pgid int, sig syscall.Signal) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.sent = append(f.sent, sent{pgid: pgid, sig: sig})

	if sig == syscall.SIGKILL || !f.ignoreTerm[pgid] {
		f.live[pgid] = false
	}

	return nil
}

func (f *fakeProcesses) requireSent(t *testing.T, want ...sent) {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	if !slices.Equal(f.sent, want) {
		t.Fatalf("signals sent %v, want %v", f.sent, want)
	}
}

func lines(groups ...string) *strings.Reader {
	return strings.NewReader(strings.Join(groups, ""))
}

func newClock() *clocktest.Fake {
	return clocktest.New(time.Date(2026, time.December, 17, 0, 0, 0, 0, time.UTC))
}

func TestReapOfNoGroupsReturnsAtOnce(t *testing.T) {
	t.Parallel()

	procs := newFakeProcesses()
	clk := newClock()

	err := Reap(lines(), procs, clk)
	if err != nil {
		t.Fatal(err)
	}

	procs.requireSent(t)
	clk.NoNext(t)
}

func TestReapTerminatesOnlyRecordedGroupsStillOwned(t *testing.T) {
	t.Parallel()

	procs := newFakeProcesses(10, 11)

	err := Reap(lines(
		watchLine(Group{PGID: 10, Leader: 1}),
		watchLine(Group{PGID: 11, Leader: 2}),
		watchLine(Group{PGID: 12, Leader: 3}),
		releaseLine(11),
	), procs, newClock())
	if err != nil {
		t.Fatal(err)
	}

	procs.requireSent(t, sent{pgid: 10, sig: syscall.SIGTERM})
}

func TestReapKillsAGroupThatOutlivesTheGrace(t *testing.T) {
	t.Parallel()

	procs := newFakeProcesses(10)
	procs.ignoreTerm[10] = true
	clk := newClock()
	done := make(chan error, 1)

	go func() { done <- Reap(lines(watchLine(Group{PGID: 10, Leader: 1})), procs, clk) }()

	deadline := clk.Next(t, grace)
	clk.Next(t, pollEvery)
	deadline.Fire()

	err, _ := testwait.Receive(t, done)
	if err != nil {
		t.Fatal(err)
	}

	procs.requireSent(t, sent{pgid: 10, sig: syscall.SIGTERM}, sent{pgid: 10, sig: syscall.SIGKILL})
}

func TestReapStopsTheGroupsAndReportsAMalformedLine(t *testing.T) {
	t.Parallel()

	procs := newFakeProcesses(10)

	err := Reap(lines(watchLine(Group{PGID: 10, Leader: 1}), "bogus\n"), procs, newClock())
	if !errors.Is(err, errMalformedLine) {
		t.Fatalf("Reap = %v, want %v", err, errMalformedLine)
	}

	procs.requireSent(t, sent{pgid: 10, sig: syscall.SIGTERM})
}

func TestReapReportsWhenItCannotTellAGroupIsOwned(t *testing.T) {
	t.Parallel()

	procs := newFakeProcesses(10)
	procs.ownedErr = errOwnership

	err := Reap(lines(watchLine(Group{PGID: 10, Leader: 1})), procs, newClock())
	if !errors.Is(err, errOwnership) {
		t.Fatalf("Reap = %v, want %v", err, errOwnership)
	}

	procs.requireSent(t)
}
