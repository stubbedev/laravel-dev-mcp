//go:build unix

// Package lazy runs a network-facing part of the stack on demand: it holds
// the part's public port itself, starts the part on the first connection,
// proxies every connection to the internal port the part listens on, and
// stops the part once no connection has been open for a while.
package lazy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/watch"
)

const (
	// StartTimeout is how long a connection waits for a started part to
	// accept on its internal port; a frontend dev server compiles slowly.
	StartTimeout = 2 * time.Minute
	// RetryEvery is how long a connection waits before it dials a started
	// part's internal port again.
	RetryEvery = 100 * time.Millisecond

	network     = "tcp"
	dialTimeout = time.Second
	anyPort     = "0"
)

// Kind names a lifecycle event of a lazy part.
type Kind string

const (
	// Idle is emitted once the part's public port is held and the part does
	// not run: at first, and each time it stopped again.
	Idle Kind = "idle"
	// Waking is emitted when a connection starts the part.
	Waking Kind = "waking"
	// Unreachable is emitted when a connection gave up waiting for the part
	// to accept on its internal port.
	Unreachable Kind = "unreachable"
)

// Event is one lifecycle event of a lazy part. Fields that do not apply to
// Kind are zero and omitted from JSON.
type Event struct {
	At   time.Time `json:"at"`
	Kind Kind      `json:"event"`
	Name string    `json:"name"`
	// After is the idle period that stopped the part, for Idle.
	After supervise.Millis `json:"after_ms,omitempty"`
	// Error is why the part ended by itself, for Idle, or why a connection
	// could not reach it, for Unreachable.
	Error string `json:"error,omitempty"`
}

// String renders e as a status line.
func (e Event) String() string {
	line := e.Name + ": " + string(e.Kind)
	if e.After != 0 {
		line += " after=" + e.After.String()
	}

	if e.Error != "" {
		line += " error=" + e.Error
	}

	return line
}

// Part is what Serve runs on demand.
type Part struct {
	// Name identifies the part in events.
	Name string
	// Public is the host:port Serve listens on for the part's clients.
	Public string
	// Internal is the host:port the part listens on once Run started it.
	Internal string
	// Run runs the part until its ctx ends; it may return earlier, when the
	// part gave up.
	Run stack.Runner
}

// Deps are the effects and settings Serve runs with.
type Deps struct {
	// Listen listens on a host:port.
	Listen func(ctx context.Context, address string) (net.Listener, error)
	// Dial connects to a host:port.
	Dial func(ctx context.Context, address string) (net.Conn, error)
	// Clock times the idle period and the start timeout, and stamps events.
	Clock clock.Clock
	// Idle is how long the part runs without an open connection.
	Idle time.Duration
	// StartTimeout bounds how long a connection waits for the part to accept.
	StartTimeout time.Duration
	// Events receives every lifecycle event, from one goroutine at a time.
	Events func(Event)
}

var (
	errNoAccept = errors.New("does not accept connections")
	errGone     = errors.New("stopped before it accepted the connection")
)

// Listen listens on address over TCP.
func Listen(ctx context.Context, address string) (net.Listener, error) {
	listener, err := new(net.ListenConfig).Listen(ctx, network, address)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", address, err)
	}

	return listener, nil
}

// Dial connects to address over TCP, giving up after a second.
func Dial(ctx context.Context, address string) (net.Conn, error) {
	dialer := new(net.Dialer)
	dialer.Timeout = dialTimeout

	conn, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", address, err)
	}

	return conn, nil
}

// FreePort is a port of host that nothing listens on now, picked by the
// kernel.
func FreePort(ctx context.Context, host string) (int, error) {
	listener, err := Listen(ctx, net.JoinHostPort(host, anyPort))
	if err != nil {
		return 0, err
	}

	addr, isTCP := listener.Addr().(*net.TCPAddr)

	closeErr := listener.Close()
	if closeErr != nil {
		return 0, fmt.Errorf("release the free port probe on %s: %w", host, closeErr)
	}

	if !isTCP {
		return 0, fmt.Errorf("free port on %s: %w %s", host, net.UnknownNetworkError(network), listener.Addr())
	}

	return addr.Port, nil
}

type run struct {
	cancel   context.CancelFunc
	done     chan struct{}
	err      error
	changes  chan watch.Batch
	restarts chan stack.Restart
	stopping bool
	idled    bool
}

type activator struct {
	part     Part
	deps     Deps
	feed     stack.Feed
	accepted chan net.Conn
	closed   chan error
	conns    int
	pending  []net.Conn
	run      *run
	relaying func()
	idle     <-chan time.Time
	stopIdle func() bool
	proxies  sync.WaitGroup
}

// Serve listens on part.Public until ctx ends. The first connection starts
// part.Run with a Feed of its own; every connection is proxied to
// part.Internal, dialled again every RetryEvery until it accepts, the part's
// Run returns or StartTimeout passes. Once no connection has been open for
// deps.Idle, Run's ctx is cancelled; connections arriving while it stops wait
// and start it again. When Run returns by itself, the connections still
// waiting for it are closed, and the next one starts it again. While the part
// does not run, change batches are dropped and restart requests answered at
// once; while it runs, both are passed on. Serve returns once ctx has ended
// and the part, the listener and every connection are closed; it returns an
// error when it cannot listen, and the error of a run of the part that ctx
// ended; a run that returned earlier is reported by its Idle event.
func Serve(ctx context.Context, part Part, deps Deps, feed stack.Feed) error {
	listener, err := deps.Listen(ctx, part.Public)
	if err != nil {
		return fmt.Errorf("%s: %w", part.Name, err)
	}

	act := &activator{
		part:     part,
		deps:     deps,
		feed:     feed,
		accepted: make(chan net.Conn),
		closed:   make(chan error),
		conns:    0,
		pending:  nil,
		run:      nil,
		relaying: func() {},
		idle:     nil,
		stopIdle: nil,
		proxies:  sync.WaitGroup{},
	}

	var accepting sync.WaitGroup

	accepting.Go(func() { act.accept(ctx, listener) })

	act.relay(func(done <-chan struct{}) { drain(done, act.feed) })
	act.emit(act.event(Idle))
	runErr := act.loop(ctx)

	closeErr := listener.Close()
	if errors.Is(closeErr, net.ErrClosed) {
		closeErr = nil
	}

	accepting.Wait()
	act.proxies.Wait()

	if closeErr != nil {
		closeErr = fmt.Errorf("%s: close %s: %w", part.Name, part.Public, closeErr)
	}

	return errors.Join(runErr, closeErr)
}

func (act *activator) accept(ctx context.Context, listener net.Listener) {
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()

	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}

		select {
		case act.accepted <- conn:
		case <-ctx.Done():
			_ = conn.Close()

			return
		}
	}
}

func (act *activator) loop(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return act.shutdown()
		case conn := <-act.accepted:
			act.admit(ctx, conn)
		case err := <-act.closed:
			act.release(err)
		case <-act.idle:
			act.idle, act.stopIdle = nil, nil
			act.stop()
		case <-act.runDone():
			act.finished(ctx)
		}
	}
}

func (act *activator) admit(ctx context.Context, conn net.Conn) {
	switch {
	case act.run == nil:
		act.start(ctx)
	case act.run.stopping:
		act.pending = append(act.pending, conn)

		return
	default:
	}

	act.dispatch(ctx, conn)
}

func (act *activator) start(ctx context.Context) {
	act.emit(act.event(Waking))

	runCtx, cancel := context.WithCancel(ctx)
	started := &run{
		cancel:   cancel,
		done:     make(chan struct{}),
		err:      nil,
		changes:  nil,
		restarts: make(chan stack.Restart),
		stopping: false,
		idled:    false,
	}

	if act.feed.Changes != nil {
		started.changes = make(chan watch.Batch)
	}

	inner := stack.Feed{Changes: started.changes, Restarts: started.restarts}

	go func() {
		defer close(started.done)

		started.err = act.part.Run(runCtx, inner)
	}()

	act.run = started
	act.relay(func(done <-chan struct{}) { forward(done, act.feed, started) })
}

func (act *activator) dispatch(ctx context.Context, conn net.Conn) {
	act.conns++
	act.disarm()

	runDone := act.run.done

	act.proxies.Go(func() {
		err := act.proxy(ctx, conn, runDone)

		select {
		case act.closed <- err:
		case <-ctx.Done():
		}
	})
}

func (act *activator) release(err error) {
	act.conns--

	if err != nil {
		event := act.event(Unreachable)
		event.Error = err.Error()
		act.emit(event)
	}

	if act.conns == 0 && act.run != nil && !act.run.stopping {
		act.idle, act.stopIdle = act.deps.Clock.Timer(act.deps.Idle)
	}
}

func (act *activator) disarm() {
	if act.stopIdle != nil {
		act.stopIdle()
	}

	act.idle, act.stopIdle = nil, nil
}

func (act *activator) stop() {
	if act.run == nil || act.run.stopping || act.conns > 0 {
		return
	}

	act.run.stopping, act.run.idled = true, true
	act.run.cancel()
}

func (act *activator) finished(ctx context.Context) {
	ended := act.run
	act.run = nil
	act.disarm()
	act.relay(func(done <-chan struct{}) { drain(done, act.feed) })
	ended.cancel()

	event := act.event(Idle)
	event.Error = supervise.ErrorText(ended.err)

	if ended.idled {
		event.After = supervise.Millis(act.deps.Idle)
	}

	act.emit(event)

	if len(act.pending) == 0 {
		return
	}

	waiting := act.pending
	act.pending = nil

	act.start(ctx)

	for _, conn := range waiting {
		act.dispatch(ctx, conn)
	}
}

func (act *activator) shutdown() error {
	act.disarm()
	act.relaying()

	for _, conn := range act.pending {
		_ = conn.Close()
	}

	act.pending = nil

	if act.run == nil {
		return nil
	}

	act.run.cancel()
	<-act.run.done

	return act.run.err
}

func (act *activator) runDone() <-chan struct{} {
	if act.run == nil {
		return nil
	}

	return act.run.done
}

func (act *activator) relay(relay func(done <-chan struct{})) {
	act.relaying()

	done := make(chan struct{})

	var relaying sync.WaitGroup

	relaying.Go(func() { relay(done) })

	act.relaying = func() {
		close(done)
		relaying.Wait()
	}
}

func forward(done <-chan struct{}, from stack.Feed, target *run) {
	for {
		select {
		case <-done:
			return
		case batch, ok := <-from.Changes:
			if !ok {
				from.Changes = nil

				continue
			}

			select {
			case target.changes <- batch:
			case <-done:
				return
			}
		case restart := <-from.Restarts:
			select {
			case target.restarts <- restart:
			case <-done:
				close(restart.Done)

				return
			}
		}
	}
}

func drain(done <-chan struct{}, from stack.Feed) {
	for {
		select {
		case <-done:
			return
		case _, ok := <-from.Changes:
			if !ok {
				from.Changes = nil
			}
		case restart := <-from.Restarts:
			close(restart.Done)
		}
	}
}

func (act *activator) event(kind Kind) Event {
	return Event{At: act.deps.Clock.Now().UTC(), Kind: kind, Name: act.part.Name, After: 0, Error: ""}
}

func (act *activator) emit(event Event) {
	if act.deps.Events != nil {
		act.deps.Events(event)
	}
}

func (act *activator) proxy(ctx context.Context, client net.Conn, runDone <-chan struct{}) error {
	stopClient := context.AfterFunc(ctx, func() { _ = client.Close() })

	defer func() {
		stopClient()

		_ = client.Close()
	}()

	backend, err := act.connect(ctx, runDone)
	if errors.Is(err, errNoAccept) {
		return err
	}

	if err != nil {
		return nil
	}

	stopBackend := context.AfterFunc(ctx, func() { _ = backend.Close() })

	defer func() {
		stopBackend()

		_ = backend.Close()
	}()

	var upstream sync.WaitGroup

	upstream.Go(func() { pipe(backend, client) })
	pipe(client, backend)
	upstream.Wait()

	return nil
}

func (act *activator) connect(ctx context.Context, runDone <-chan struct{}) (net.Conn, error) {
	deadline := act.deps.Clock.Now().Add(act.deps.StartTimeout)

	for {
		conn, err := act.deps.Dial(ctx, act.part.Internal)
		if err == nil {
			return conn, nil
		}

		if !act.deps.Clock.Now().Before(deadline) {
			return nil, fmt.Errorf("%s %w after %v: %w", act.part.Internal, errNoAccept, act.deps.StartTimeout, err)
		}

		fire, stop := act.deps.Clock.Timer(RetryEvery)

		select {
		case <-fire:
		case <-runDone:
			stop()

			return nil, fmt.Errorf("%s: %w", act.part.Name, errGone)
		case <-ctx.Done():
			stop()

			return nil, fmt.Errorf("%s: %w", act.part.Name, ctx.Err())
		}
	}
}

type writeCloser interface {
	CloseWrite() error
}

func pipe(dst, src net.Conn) {
	_, err := io.Copy(dst, src)

	half, ok := dst.(writeCloser)
	if err != nil || !ok {
		_ = dst.Close()
		_ = src.Close()

		return
	}

	_ = half.CloseWrite()
}
