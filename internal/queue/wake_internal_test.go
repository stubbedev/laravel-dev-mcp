package queue

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/clock/clocktest"
	"github.com/stubbedev/laraveld/internal/resp"
	"github.com/stubbedev/laraveld/internal/resp/resptest"
)

const (
	testWait   = 5 * time.Second
	burstSize  = 10
	wakeFlags  = "Ex"
	wakeAlways = "AKE"
)

func watchedQueues() []string { return []string{testQueue, testHashTagged} }

type wakeRun struct {
	wake *Wake
	lost chan error
	done chan error
}

func startWake(t *testing.T, addr string, clk clock.Clock) wakeRun {
	t.Helper()

	target := resp.Target{Addr: addr, Username: "", Password: "", DB: 0}

	return runWake(t, clk, func(deps WakeDeps) *Wake {
		return wakeOn(target, RedisKeys{prefix: testRedisPrefix}, append(watchedQueues(), testQueue), deps)
	})
}

func runWake(t *testing.T, clk clock.Clock, open func(WakeDeps) *Wake) wakeRun {
	t.Helper()

	run := wakeRun{wake: nil, lost: make(chan error, burstSize), done: make(chan error, 1)}
	run.wake = open(WakeDeps{Clock: clk, Lost: func(err error) { run.lost <- err }})

	ctx, cancel := context.WithCancel(t.Context())

	go func() { run.done <- run.wake.Run(ctx) }()

	t.Cleanup(func() {
		cancel()

		err := <-run.done
		if err != nil && !errors.Is(err, ErrWakeUnavailable) {
			t.Errorf("Run after cancel = %v, want nil", err)
		}
	})

	return run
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

func TestWakeTurnsKeyspaceNotificationsOn(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	subscribed(t, srv, clock.System{})

	if got, want := srv.Config(resp.NotifyKeyspaceEvents), wakeFlags+resp.EventsKeyspace+classFlags; got != want {
		t.Errorf("%s = %q, want %q", resp.NotifyKeyspaceEvents, got, want)
	}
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
	timers.Next(t, wakeCoalesce).Fire()
	run.wantWake(t, []string{testQueue})

	srv.ZAdd(redisList(testHashTagged)+redisDelayedSuffix, at(60), "later")
	timers.Next(t, wakeCoalesce).Fire()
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

	timers.Next(t, wakeCoalesce).Fire()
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
	run.wantNoWake(t, 2*wakeCoalesce)
}

func TestWakeUnavailableWhenConfigSetIsRefused(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.RefuseConfigSet()

	run := startWake(t, srv.Addr(), clock.System{})
	run.wantUnavailable(t)
}

func (r wakeRun) wantUnavailable(t *testing.T) {
	t.Helper()

	var err error

	select {
	case err = <-r.done:
		r.done <- err
	case <-time.After(testWait):
		t.Fatal("Run kept going after CONFIG SET was refused")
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
	run.wantNoWake(t, wakeCoalesce)

	srv.RPush(redisList(testQueue), "job")
	timers.Next(t, wakeCoalesce).Fire()
	run.wantWake(t, []string{testQueue})
}

func TestWakeBacksOffUpToThirtySeconds(t *testing.T) {
	t.Parallel()

	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := listener.Addr().String()
	_ = listener.Close()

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
