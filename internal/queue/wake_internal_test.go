package queue

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/clock/clocktest"
	"github.com/stubbedev/laraveld/internal/resp"
	"github.com/stubbedev/laraveld/internal/resp/resptest"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/testnet"
)

const (
	testWait   = 5 * time.Second
	burstSize  = 10
	wakeFlags  = "Ex"
	wakeAlways = "AKE"
)

func watchedQueues() []string { return []string{testQueue, testHashTagged} }

type wakeRun struct {
	wake     *Wake
	lost     chan error
	released chan string
	done     chan error
	cancel   context.CancelFunc
}

func startWake(t *testing.T, addr string, clk clock.Clock) wakeRun {
	t.Helper()

	return startWakeClaiming(t, addr, clk, testClaims(t, t.TempDir(), os.Getpid()))
}

func testClaims(t *testing.T, home string, pid int) rundir.Claims {
	t.Helper()

	claims, err := rundir.NewClaims(home, pid)
	if err != nil {
		t.Fatal(err)
	}

	return claims
}

func startWakeClaiming(t *testing.T, addr string, clk clock.Clock, claims rundir.Claims) wakeRun {
	t.Helper()

	target := resp.Target{Network: resp.NetworkTCP, Addr: addr, Username: "", Password: "", DB: 0}

	return runWake(t, clk, claims, func(deps WakeDeps) *Wake {
		store := resp.NewStandalone(target)

		return wakeOn(store, RedisKeys{prefix: testRedisPrefix}, append(watchedQueues(), testQueue), deps)
	})
}

func runWake(t *testing.T, clk clock.Clock, claims rundir.Claims, open func(WakeDeps) *Wake) wakeRun {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	run := wakeRun{
		wake:     nil,
		lost:     make(chan error, burstSize),
		released: make(chan string, burstSize),
		done:     make(chan error, 1),
		cancel:   cancel,
	}
	run.wake = open(WakeDeps{
		Clock:    clk,
		Lost:     func(err error) { run.lost <- err },
		Claims:   claims,
		Released: func(msg string) { run.released <- msg },
	})

	go func() { run.done <- run.wake.Run(ctx) }()

	t.Cleanup(func() { run.stop(t) })

	return run
}

func (r wakeRun) stop(t *testing.T) {
	t.Helper()

	r.cancel()

	select {
	case err := <-r.done:
		r.done <- err

		if err != nil && !errors.Is(err, ErrWakeUnavailable) {
			t.Errorf("Run after cancel = %v, want nil", err)
		}
	case <-time.After(testWait):
		t.Fatal("Run kept going after its context ended")
	}
}

func subscribed(t *testing.T, srv *resptest.Server, clk clock.Clock) wakeRun {
	t.Helper()

	srv.SetConfig(resp.NotifyKeyspaceEvents, wakeFlags)

	run := startWake(t, srv.Addr(), clk)
	run.wantWake(t, watchedQueues())

	return run
}

func (r wakeRun) wantWake(t *testing.T, want []string) {
	t.Helper()

	select {
	case got := <-r.wake.Wakes():
		if !slices.Equal(got, want) {
			t.Fatalf("wake for %q, want %q", got, want)
		}
	case err := <-r.done:
		t.Fatalf("Run returned %v, want a wake for %q", err, want)
	case <-time.After(testWait):
		t.Fatalf("no wake, want one for %q", want)
	}
}

func (r wakeRun) wantNoWake(t *testing.T, within time.Duration) {
	t.Helper()

	select {
	case got := <-r.wake.Wakes():
		t.Fatalf("wake for %q, want none", got)
	case <-time.After(within):
	}
}

func (r wakeRun) wantReleased(t *testing.T, outcome string) {
	t.Helper()

	select {
	case msg := <-r.released:
		if !strings.HasPrefix(msg, outcome) {
			t.Errorf("released: %q, want it to say %q", msg, outcome)
		}
	default:
		t.Errorf("nothing said on release, want %q", outcome)
	}
}

func wantKeyspaceEvents(t *testing.T, srv *resptest.Server, want string) {
	t.Helper()

	if got := srv.Config(resp.NotifyKeyspaceEvents); got != want {
		t.Errorf("%s = %q, want %q", resp.NotifyKeyspaceEvents, got, want)
	}
}

func TestWakeRestoresKeyspaceEventsOnExit(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	run := startWake(t, srv.Addr(), clock.System{})
	run.wantWake(t, watchedQueues())
	wantKeyspaceEvents(t, srv, resptest.KeyspaceEvents(resp.EventsKeyspace+classFlags))

	run.stop(t)
	run.wantReleased(t, "restored")
	wantKeyspaceEvents(t, srv, "")
}

func TestWakeRestoresKeyspaceEventsOnlyOnceTheLastLaraveldExits(t *testing.T) {
	t.Parallel()

	for name, secondAddr := range map[string]func(*resptest.Server) string{
		"same address":    (*resptest.Server).Addr,
		"another address": func(srv *resptest.Server) string { return net.JoinHostPort("localhost", srv.Port()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := resptest.Start(t)
			wantRestoredByTheLast(t, srv, srv.Addr(), secondAddr(srv))
		})
	}
}

func wantRestoredByTheLast(t *testing.T, srv *resptest.Server, firstAddr, secondAddr string) {
	t.Helper()

	home := t.TempDir()

	first := startWakeClaiming(t, firstAddr, clock.System{}, testClaims(t, home, os.Getpid()))
	first.wantWake(t, watchedQueues())

	second := startWakeClaiming(t, secondAddr, clock.System{}, testClaims(t, home, os.Getppid()))
	second.wantWake(t, watchedQueues())

	first.stop(t)

	if len(first.released) != 0 {
		t.Errorf("the first to exit said %q, want nothing while another laraveld needs the events", <-first.released)
	}

	wantKeyspaceEvents(t, srv, resptest.KeyspaceEvents(resp.EventsKeyspace+classFlags))

	second.stop(t)
	second.wantReleased(t, "restored")
	wantKeyspaceEvents(t, srv, "")
}

func TestWakeLeavesKeyspaceEventsOfARestartedServerAlone(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	run := startWake(t, srv.Addr(), clock.System{})
	run.wantWake(t, watchedQueues())

	raised := srv.Config(resp.NotifyKeyspaceEvents)

	srv.Restart()
	srv.SetConfig(resp.NotifyKeyspaceEvents, raised)

	run.stop(t)

	select {
	case err := <-run.lost:
		if !errors.Is(err, errServerRestarted) || !errors.Is(err, rundir.ErrSettingGone) {
			t.Errorf("lost %v on release, want errServerRestarted, a rundir.ErrSettingGone", err)
		}
	default:
		t.Error("nothing lost on release, want errServerRestarted")
	}

	wantKeyspaceEvents(t, srv, raised)
}

func TestWakeLeavesKeyspaceEventsSomeoneElseChanged(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	run := startWake(t, srv.Addr(), clock.System{})
	run.wantWake(t, watchedQueues())

	srv.SetConfig(resp.NotifyKeyspaceEvents, wakeAlways)

	run.stop(t)
	run.wantReleased(t, "left")
	wantKeyspaceEvents(t, srv, wakeAlways)
}

func TestWakeRestoresKeyspaceEventsACrashedLaraveldTurnedOn(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	home := t.TempDir()
	setting := &keyspaceSetting{
		target: resp.Target{Network: resp.NetworkTCP, Addr: srv.Addr(), Username: "", Password: "", DB: 0},
		server: "",
		conn:   nil,
	}

	crashing := exec.CommandContext(t.Context(), "sleep", "60")

	err := crashing.Start()
	if err != nil {
		t.Fatal(err)
	}

	err = errors.Join(
		testClaims(t, home, crashing.Process.Pid).Raise(t.Context(), srv.RunID(), setting, withAllFlags),
		setting.Close(),
		crashing.Process.Kill(),
	)
	if err != nil {
		t.Fatalf("claim as a laraveld that then crashed: %v", err)
	}

	_ = crashing.Wait()

	run := startWakeClaiming(t, srv.Addr(), clock.System{}, testClaims(t, home, os.Getpid()))
	run.wantWake(t, watchedQueues())

	run.stop(t)
	run.wantReleased(t, "restored")
	wantKeyspaceEvents(t, srv, "")
}

func TestWakeTurnsKeyspaceNotificationsOn(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	subscribed(t, srv, clock.System{})

	wantKeyspaceEvents(t, srv, resptest.KeyspaceEvents(wakeFlags+resp.EventsKeyspace+classFlags))
}

func TestWakeLeavesSufficientFlagsAlone(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.SetConfig(resp.NotifyKeyspaceEvents, wakeAlways)
	srv.RefuseConfigSet()

	run := startWake(t, srv.Addr(), clock.System{})
	run.wantWake(t, watchedQueues())

	if got := srv.Config(resp.NotifyKeyspaceEvents); got != wakeAlways {
		t.Errorf("%s = %q, want it left at %q", resp.NotifyKeyspaceEvents, got, wakeAlways)
	}
}

func TestWakePushWakesItsQueueAfterTheWindow(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	timers := clocktest.New(time.Time{})
	run := subscribed(t, srv, timers)

	srv.RPush(redisList(testQueue), "job")
	timers.Next(t, WakeCoalesce).Fire()
	run.wantWake(t, []string{testQueue})

	srv.ZAdd(redisList(testHashTagged)+redisDelayedSuffix, at(60), "later")
	timers.Next(t, WakeCoalesce).Fire()
	run.wantWake(t, []string{testHashTagged})
}

func TestWakeIgnoresUnwatchedKeysAndEvents(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.ZAdd(redisList(testQueue)+redisDelayedSuffix, at(60), "later")

	timers := clocktest.New(time.Time{})
	run := subscribed(t, srv, timers)

	srv.SetConfig(resp.NotifyKeyspaceEvents, wakeAlways)
	srv.RPush(redisList(testOtherQueue), "job")
	srv.ZAdd(redisList(testQueue)+redisReservedSuffix, at(60), "in-flight")
	srv.RPush(testRedisPrefix+"cache", "value")
	srv.Del(redisList(testQueue) + redisDelayedSuffix)
	srv.RPush(redisList(testHashTagged), "job")

	timers.Next(t, WakeCoalesce).Fire()
	run.wantWake(t, []string{testHashTagged})
}

func TestWakeCoalescesABurst(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	run := subscribed(t, srv, clock.System{})

	for range burstSize {
		srv.RPush(redisList(testQueue), "job")
	}

	run.wantWake(t, []string{testQueue})
	run.wantNoWake(t, 2*WakeCoalesce)
}

func TestWakeUnavailableWhenConfigSetIsRefused(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.RefuseConfigSet()

	run := startWake(t, srv.Addr(), clock.System{})
	run.wantUnavailable(t)
}

func TestWakeUnavailableWhenInfoIsRefused(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.RefuseInfo()

	run := startWake(t, srv.Addr(), clock.System{})
	run.wantUnavailable(t)
	wantKeyspaceEvents(t, srv, "")
}

func (r wakeRun) wantUnavailable(t *testing.T) {
	t.Helper()

	var err error

	select {
	case err = <-r.done:
		r.done <- err
	case <-time.After(testWait):
		t.Fatal("Run kept going after a command it needs was refused")
	}

	if !errors.Is(err, ErrWakeUnavailable) {
		t.Fatalf("Run = %v, want ErrWakeUnavailable", err)
	}

	msg := err.Error()
	if strings.Contains(msg, "\n") || !strings.Contains(msg, resp.NotifyKeyspaceEvents) ||
		!strings.Contains(msg, resp.EventsKeyspace+classFlags) {
		t.Errorf(
			"message %q is not one line naming %s and %s",
			msg,
			resp.NotifyKeyspaceEvents,
			resp.EventsKeyspace+classFlags,
		)
	}

	if len(r.lost) != 0 || len(r.wake.Wakes()) != 0 {
		t.Errorf("refusal reported %d losses and %d wakes, want none", len(r.lost), len(r.wake.Wakes()))
	}
}

func TestWakeResubscribesAndWakesEveryQueueOnce(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	timers := clocktest.New(time.Time{})
	run := subscribed(t, srv, timers)

	srv.DropConnections()

	select {
	case lostErr := <-run.lost:
		if lostErr == nil {
			t.Fatal("dropped subscription was reported without a reason")
		}
	case <-time.After(testWait):
		t.Fatal("dropped subscription was not reported")
	}

	timers.Next(t, clock.Backoff(1)).Fire()
	run.wantWake(t, watchedQueues())
	run.wantNoWake(t, WakeCoalesce)

	srv.RPush(redisList(testQueue), "job")
	timers.Next(t, WakeCoalesce).Fire()
	run.wantWake(t, []string{testQueue})
}

func TestWakeBacksOffUpToThirtySeconds(t *testing.T) {
	t.Parallel()

	addr := testnet.FreeAddr(t)
	timers := clocktest.New(time.Time{})
	run := startWake(t, addr, timers)

	backoffs := []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 30 * time.Second, 30 * time.Second,
	}

	for _, want := range backoffs {
		timers.Next(t, want).Fire()

		if len(run.lost) == 0 {
			t.Fatalf("failure before the %v backoff was not reported", want)
		}

		lostErr := <-run.lost
		if lostErr == nil {
			t.Fatalf("failure before the %v backoff was reported without a reason", want)
		}
	}
}

func TestWakeWithoutClaimsFailsAndLeavesKeyspaceEventsAlone(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)

	var unmade rundir.Claims

	run := startWakeClaiming(t, srv.Addr(), clock.System{}, unmade)

	select {
	case err := <-run.done:
		run.done <- nil

		if !errors.Is(err, rundir.ErrNoClaims) {
			t.Errorf("Run without claims = %v, want rundir.ErrNoClaims", err)
		}
	case <-time.After(testWait):
		t.Fatal("Run without claims kept going")
	}

	wantKeyspaceEvents(t, srv, "")
}
