//go:build unix

package watchshare

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/testwait"
	"github.com/stubbedev/laraveld/internal/watch"
)

const (
	testLinger = 200 * time.Millisecond
	appDir     = "app"
	changed    = "app/a.php"
)

var errSpawnFailed = errors.New("spawn failed")

type inProcess struct {
	linger  time.Duration
	spawned atomic.Int32
}

func newInProcess() *inProcess {
	return &inProcess{linger: testLinger, spawned: atomic.Int32{}}
}

func (p *inProcess) spawn(req Request) (<-chan error, error) {
	p.spawned.Add(1)

	exited := make(chan error, 1)

	go func() {
		err := Serve(context.Background(), req, p.linger)
		exited <- err
	}()

	return exited, nil
}

func request(t *testing.T) Request {
	t.Helper()

	root := t.TempDir()
	testfs.Mkdir(t, root+"/"+appDir)

	resolved := watch.LaravelDefaults
	resolved.Root = root
	resolved.Include = []string{appDir}
	resolved.Debounce = 20 * time.Millisecond

	place, err := rundir.Watcher(t.TempDir(), Key(resolved))
	if err != nil {
		t.Fatalf("rundir.Watcher = %v", err)
	}

	return Request{Options: resolved, Place: place}
}

func mustSubscribe(ctx context.Context, t *testing.T, req Request, spawn Spawner) <-chan watch.Batch {
	t.Helper()

	batches, err := Subscribe(ctx, req, spawn)
	if err != nil {
		t.Fatalf("Subscribe = %v", err)
	}

	return batches
}

func receiveChange(t *testing.T, batches <-chan watch.Batch) {
	t.Helper()

	batch, ok := testwait.Receive(t, batches)
	if !ok || batch.Err != nil || !slices.Contains(batch.Paths, changed) {
		t.Fatalf("batch = %+v (open %t), want %s", batch, ok, changed)
	}
}

func TestSubscribersShareOneWatcher(t *testing.T) {
	t.Parallel()

	req := request(t)
	watcher := newInProcess()

	first := mustSubscribe(t.Context(), t, req, watcher.spawn)
	second := mustSubscribe(t.Context(), t, req, watcher.spawn)

	testfs.WriteTree(t, req.Options.Root, map[string]string{changed: "a"})

	receiveChange(t, first)
	receiveChange(t, second)

	if got := watcher.spawned.Load(); got != 1 {
		t.Errorf("spawned %d watchers, want 1", got)
	}
}

func TestConcurrentSubscribersEndUpOnOneWatcher(t *testing.T) {
	t.Parallel()

	const subscribers = 8

	req := request(t)
	watcher := newInProcess()

	streams := make([]<-chan watch.Batch, subscribers)
	errs := make([]error, subscribers)

	var subscribing sync.WaitGroup

	for i := range streams {
		subscribing.Go(func() { streams[i], errs[i] = Subscribe(t.Context(), req, watcher.spawn) })
	}

	subscribing.Wait()

	err := errors.Join(errs...)
	if err != nil {
		t.Fatalf("Subscribe = %v", err)
	}

	testfs.WriteTree(t, req.Options.Root, map[string]string{changed: "a"})

	for _, batches := range streams {
		receiveChange(t, batches)
	}
}

func TestTheWatcherLeavesAfterTheLastSubscriberAndComesBack(t *testing.T) {
	t.Parallel()

	req := request(t)
	watcher := newInProcess()

	ctx, cancel := context.WithCancel(t.Context())
	first := mustSubscribe(ctx, t, req, watcher.spawn)

	cancel()

	if _, ok := testwait.Receive(t, first); ok {
		t.Fatal("the stream of a cancelled subscription stays open")
	}

	time.Sleep(3 * testLinger)

	again := mustSubscribe(t.Context(), t, req, watcher.spawn)
	testfs.WriteTree(t, req.Options.Root, map[string]string{changed: "a"})
	receiveChange(t, again)

	if got := watcher.spawned.Load(); got != 2 {
		t.Errorf("spawned %d watchers, want a second once the first lingered out", got)
	}
}

func TestAWatcherThatFailsToStartFailsTheSubscription(t *testing.T) {
	t.Parallel()

	req := request(t)
	failing := func(Request) (<-chan error, error) {
		exited := make(chan error, 1)
		exited <- errSpawnFailed

		return exited, nil
	}

	_, err := Subscribe(t.Context(), req, failing)
	if !errors.Is(err, errSpawnFailed) || !errors.Is(err, errWatcherExited) {
		t.Errorf("Subscribe = %v, want the watcher's exit", err)
	}
}

func TestAVanishedWatcherEndsTheStreamWithAnError(t *testing.T) {
	t.Parallel()

	req := request(t)
	ctx, stopWatcher := context.WithCancel(t.Context())

	watcher := func(req Request) (<-chan error, error) {
		exited := make(chan error, 1)

		go func() { exited <- Serve(ctx, req, time.Hour) }()

		return exited, nil
	}

	batches := mustSubscribe(t.Context(), t, req, watcher)

	stopWatcher()

	batch, ok := testwait.Receive(t, batches)
	if !ok || !errors.Is(batch.Err, errWatcherGone) {
		t.Errorf("batch = %+v (open %t), want %v", batch, ok, errWatcherGone)
	}
}
