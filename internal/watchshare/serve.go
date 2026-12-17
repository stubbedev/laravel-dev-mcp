//go:build unix

package watchshare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"sync"
	"time"

	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/watch"
)

// Linger is how long a watcher keeps watching after its last subscriber has
// gone, so a command restarted at once finds it still running.
const Linger = 2 * time.Second

const lockTimeout = 10 * time.Second

// Serve is the watcher of req: it watches req.Options and serves the batches
// to every subscriber at req.Place.Socket until none has been connected for
// linger, or ctx ends. It returns nil at once when another watcher already
// serves the socket, and the watch error after passing it to the
// subscribers when watching fails.
func Serve(ctx context.Context, req Request, linger time.Duration) error {
	lock, err := lockWatcher(ctx, req.Place)
	if lock == nil || err != nil {
		return err
	}

	defer func() { _ = lock.Close() }()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	batches, err := watch.Start(ctx, req.Options)
	if err != nil {
		return fmt.Errorf("watch %s: %w", req.Options.Root, err)
	}

	listener, err := listen(req.Place)
	if err != nil {
		return err
	}

	return newHub(listener).run(ctx, batches, linger)
}

func lockWatcher(ctx context.Context, place rundir.WatcherPlace) (*os.File, error) {
	ctx, cancel := context.WithTimeout(ctx, lockTimeout)
	defer cancel()

	for {
		lock, err := rundir.LockWatcher(place)
		if !errors.Is(err, rundir.ErrLocked) {
			return lock, err //nolint:wrapcheck // rundir names the lock
		}

		var dialer net.Dialer

		conn, dialErr := dialer.DialContext(ctx, unixNetwork, place.Socket)
		if dialErr == nil {
			return nil, conn.Close() //nolint:wrapcheck // closing a probe connection
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for the watcher lock %s: %w", place.Lock, ctx.Err())
		case <-time.After(retryEvery):
		}
	}
}

func listen(place rundir.WatcherPlace) (*net.UnixListener, error) {
	err := place.EnsureSocketDir()
	if err != nil {
		return nil, err //nolint:wrapcheck // rundir names the directory
	}

	err = os.Remove(place.Socket)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("remove the stale watcher socket %s: %w", place.Socket, err)
	}

	listener, err := net.ListenUnix(unixNetwork, &net.UnixAddr{Name: place.Socket, Net: unixNetwork})
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", place.Socket, err)
	}

	return listener, nil
}

type subscriber struct {
	conn    net.Conn
	batches chan watch.Batch
}

type hub struct {
	listener    *net.UnixListener
	accepted    chan net.Conn
	gone        chan *subscriber
	done        chan struct{}
	subscribers map[*subscriber]struct{}
	running     sync.WaitGroup
}

func newHub(listener *net.UnixListener) *hub {
	return &hub{
		listener:    listener,
		accepted:    make(chan net.Conn),
		gone:        make(chan *subscriber),
		done:        make(chan struct{}),
		subscribers: make(map[*subscriber]struct{}),
		running:     sync.WaitGroup{},
	}
}

func (h *hub) run(ctx context.Context, batches <-chan watch.Batch, linger time.Duration) error {
	h.running.Go(h.accept)

	idle := time.NewTimer(linger)
	defer idle.Stop()

	for {
		select {
		case <-ctx.Done():
			return h.shutdown(nil)
		case <-idle.C:
			return h.shutdown(nil)
		case conn := <-h.accepted:
			h.subscribe(conn)
			idle.Stop()
		case gone := <-h.gone:
			h.unsubscribe(gone)

			if len(h.subscribers) == 0 {
				idle.Reset(linger)
			}
		case batch, open := <-batches:
			if !open || batch.Err != nil {
				h.publish(batch)

				return h.shutdown(batch.Err)
			}

			h.publish(batch)
		}
	}
}

func (h *hub) publish(batch watch.Batch) {
	if batch.Paths == nil && batch.Err == nil {
		return
	}

	for subscribed := range h.subscribers {
		watch.Deliver(subscribed.batches, batch)
	}
}

func (h *hub) accept() {
	for {
		conn, err := h.listener.Accept()
		if err != nil {
			return
		}

		select {
		case h.accepted <- conn:
		case <-h.done:
			_ = conn.Close()

			return
		}
	}
}

func (h *hub) subscribe(conn net.Conn) {
	subscribed := &subscriber{conn: conn, batches: make(chan watch.Batch, 1)}
	h.subscribers[subscribed] = struct{}{}

	h.running.Go(func() { writeFrames(subscribed) })
	h.running.Go(func() { h.read(subscribed) })
}

func (h *hub) unsubscribe(gone *subscriber) {
	if _, ok := h.subscribers[gone]; !ok {
		return
	}

	delete(h.subscribers, gone)
	close(gone.batches)
}

func writeFrames(subscribed *subscriber) {
	defer func() { _ = subscribed.conn.Close() }()

	encoder := json.NewEncoder(subscribed.conn)

	err := encoder.Encode(frame{Ready: true, Paths: nil, Error: ""})

	for batch := range subscribed.batches {
		if err != nil {
			continue
		}

		next := frame{Ready: false, Paths: batch.Paths, Error: ""}
		if batch.Err != nil {
			next.Error = batch.Err.Error()
		}

		err = encoder.Encode(next)
	}
}

func (h *hub) read(subscribed *subscriber) {
	_, _ = io.Copy(io.Discard, subscribed.conn)

	select {
	case h.gone <- subscribed:
	case <-h.done:
	}
}

func (h *hub) shutdown(cause error) error {
	close(h.done)

	err := h.listener.Close()

	for subscribed := range h.subscribers {
		close(subscribed.batches)
	}

	h.running.Wait()

	return errors.Join(cause, err)
}
