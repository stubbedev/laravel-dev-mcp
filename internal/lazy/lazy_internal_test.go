//go:build unix

package lazy

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/clock/clocktest"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/testnet"
	"github.com/stubbedev/laraveld/internal/testwait"
	"github.com/stubbedev/laraveld/internal/watch"
	"github.com/stubbedev/laraveld/internal/watch/watchtest"
)

const (
	partName  = "web"
	idle      = 10 * time.Minute
	ping      = "ping"
	eventsCap = 64
)

var errGaveUp = errors.New("gave up")

type harness struct {
	clock  *clocktest.Fake
	public string
	events chan Event
	cancel context.CancelFunc
	served chan error
}

func serveLazily(t *testing.T, internal string, runner stack.Runner, feed stack.Feed) *harness {
	t.Helper()

	return serveWithin(t, internal, runner, feed, StartTimeout)
}

func serveWithin(
	t *testing.T, internal string, runner stack.Runner, feed stack.Feed, startTimeout time.Duration,
) *harness {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	lazy := &harness{
		clock:  clocktest.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		public: testnet.FreeAddr(t),
		events: make(chan Event, eventsCap),
		cancel: cancel,
		served: make(chan error, 1),
	}

	deps := Deps{
		Listen:       Listen,
		Dial:         Dial,
		Clock:        lazy.clock,
		Idle:         idle,
		StartTimeout: startTimeout,
		Events:       func(event Event) { lazy.events <- event },
	}

	go func() {
		lazy.served <- Serve(ctx, Part{Name: partName, Public: lazy.public, Internal: internal, Run: runner}, deps, feed)
	}()

	t.Cleanup(func() {
		cancel()

		err, _ := testwait.Receive(t, lazy.served)
		if err != nil {
			t.Error(err)
		}
	})

	lazy.expect(t, Idle)

	return lazy
}

func (lazy *harness) expect(t *testing.T, kind Kind) Event {
	t.Helper()

	event, _ := testwait.Receive(t, lazy.events)
	if event.Kind != kind || event.Name != partName {
		t.Fatalf("event %v, want %s: %s", event, partName, kind)
	}

	return event
}

func (lazy *harness) dial(t *testing.T) net.Conn {
	t.Helper()

	conn, err := Dial(t.Context(), lazy.public)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

func echo(t *testing.T, conn net.Conn) {
	t.Helper()

	_, err := io.WriteString(conn, ping)
	if err != nil {
		t.Fatal(err)
	}

	reply := make([]byte, len(ping))

	err = conn.SetReadDeadline(time.Now().Add(testwait.Timeout))
	if err != nil {
		t.Fatal(err)
	}

	_, err = io.ReadFull(conn, reply)
	if err != nil || string(reply) != ping {
		t.Fatalf("reply %q, %v; want %q", reply, err, ping)
	}
}

func closedByPeer(t *testing.T, conn net.Conn) {
	t.Helper()

	err := conn.SetReadDeadline(time.Now().Add(testwait.Timeout))
	if err != nil {
		t.Fatal(err)
	}

	_, err = conn.Read(make([]byte, 1))
	if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !isReset(err) {
		t.Fatalf("read = %v, want the connection closed", err)
	}
}

func isReset(err error) bool {
	var opErr *net.OpError

	return errors.As(err, &opErr) && !opErr.Timeout()
}

type echoServer struct {
	listener *net.TCPListener
	address  string
	starts   chan stack.Feed
	stopping chan struct{}
	stopped  chan struct{}
	hold     chan struct{}
}

func newEchoServer(t *testing.T) *echoServer {
	t.Helper()

	listener, _ := testnet.Listen(t)

	tcp, ok := listener.(*net.TCPListener)
	if !ok {
		t.Fatalf("listener %T, want *net.TCPListener", listener)
	}

	return &echoServer{
		listener: tcp,
		address:  listener.Addr().String(),
		starts:   make(chan stack.Feed, eventsCap),
		stopping: make(chan struct{}, eventsCap),
		stopped:  make(chan struct{}, eventsCap),
		hold:     nil,
	}
}

func (s *echoServer) run(ctx context.Context, feed stack.Feed) error {
	s.starts <- feed

	_ = s.listener.SetDeadline(time.Time{})
	stopAccept := context.AfterFunc(ctx, func() { _ = s.listener.SetDeadline(time.Unix(1, 0)) })

	defer stopAccept()

	var conns sync.WaitGroup

	for {
		conn, err := s.listener.Accept()
		if err != nil {
			break
		}

		stopConn := context.AfterFunc(ctx, func() { _ = conn.Close() })

		conns.Go(func() {
			defer stopConn()

			_, _ = io.Copy(conn, conn)
			_ = conn.Close()
		})
	}

	conns.Wait()

	s.stopping <- struct{}{}

	if s.hold != nil {
		<-s.hold
	}

	s.stopped <- struct{}{}

	return nil
}

func TestServeStartsOnTheFirstConnectionAndProxies(t *testing.T) {
	t.Parallel()

	server := newEchoServer(t)
	lazy := serveLazily(t, server.address, server.run, stack.Feed{Changes: nil, Restarts: nil})

	if len(server.starts) != 0 {
		t.Fatal("the part started before any connection")
	}

	first := lazy.dial(t)
	lazy.expect(t, Waking)
	echo(t, first)

	second := lazy.dial(t)
	echo(t, second)

	if len(server.starts) != 1 {
		t.Errorf("started %d times, want once", len(server.starts))
	}
}

func TestServeStopsAfterIdleAndStartsAgain(t *testing.T) {
	t.Parallel()

	server := newEchoServer(t)
	lazy := serveLazily(t, server.address, server.run, stack.Feed{Changes: nil, Restarts: nil})

	conn := lazy.dial(t)
	lazy.expect(t, Waking)
	echo(t, conn)

	_ = conn.Close()

	timer := lazy.clock.Next(t, idle)
	if len(server.stopped) != 0 {
		t.Fatal("stopped before the idle period passed")
	}

	timer.Fire()
	testwait.Receive(t, server.stopped)

	if stopped := lazy.expect(t, Idle); stopped.After.String() != idle.String() || stopped.Error != "" {
		t.Errorf("idle event %v, want after=%v and no error", stopped, idle)
	}

	again := lazy.dial(t)
	lazy.expect(t, Waking)
	echo(t, again)

	if len(server.starts) != 2 {
		t.Errorf("started %d times, want twice", len(server.starts))
	}
}

func TestServeKeepsRunningWhileAConnectionIsOpen(t *testing.T) {
	t.Parallel()

	server := newEchoServer(t)
	lazy := serveLazily(t, server.address, server.run, stack.Feed{Changes: nil, Restarts: nil})

	kept := lazy.dial(t)
	lazy.expect(t, Waking)
	echo(t, kept)

	closing := lazy.dial(t)
	echo(t, closing)
	_ = closing.Close()

	echo(t, kept)
	lazy.clock.NoNext(t)

	_ = kept.Close()

	lazy.clock.Next(t, idle)
}

func TestServeConnectionWhileStoppingWaitsAndStartsAgain(t *testing.T) {
	t.Parallel()

	server := newEchoServer(t)
	server.hold = make(chan struct{})
	lazy := serveLazily(t, server.address, server.run, stack.Feed{Changes: nil, Restarts: nil})

	conn := lazy.dial(t)
	lazy.expect(t, Waking)
	echo(t, conn)
	_ = conn.Close()

	lazy.clock.Next(t, idle).Fire()
	testwait.Receive(t, server.stopping)

	waiting := lazy.dial(t)

	_, err := io.WriteString(waiting, ping)
	if err != nil {
		t.Fatal(err)
	}

	close(server.hold)
	lazy.expect(t, Idle)
	lazy.expect(t, Waking)

	reply := make([]byte, len(ping))

	_, err = io.ReadFull(waiting, reply)
	if err != nil || string(reply) != ping {
		t.Fatalf("reply %q, %v; want %q", reply, err, ping)
	}
}

func TestServeClosesWaitingConnectionsWhenThePartGivesUp(t *testing.T) {
	t.Parallel()

	starts := make(chan struct{}, eventsCap)
	gaveUp := func(context.Context, stack.Feed) error {
		starts <- struct{}{}

		return errGaveUp
	}
	lazy := serveLazily(t, testnet.FreeAddr(t), gaveUp, stack.Feed{Changes: nil, Restarts: nil})

	conn := lazy.dial(t)
	lazy.expect(t, Waking)
	closedByPeer(t, conn)

	if ended := lazy.expect(t, Idle); ended.Error != errGaveUp.Error() || ended.After != 0 {
		t.Errorf("idle event %v, want error=%v and no idle period", ended, errGaveUp)
	}

	lazy.dial(t)
	lazy.expect(t, Waking)
	lazy.expect(t, Idle)
	testwait.Receive(t, starts)
	testwait.Receive(t, starts)
}

func TestServeClosesAConnectionAfterTheStartTimeout(t *testing.T) {
	t.Parallel()

	const tries = 3

	silent := func(ctx context.Context, _ stack.Feed) error {
		<-ctx.Done()

		return nil
	}
	lazy := serveWithin(t, testnet.FreeAddr(t), silent, stack.Feed{Changes: nil, Restarts: nil}, tries*RetryEvery)

	conn := lazy.dial(t)
	lazy.expect(t, Waking)

	for range tries {
		lazy.clock.Next(t, RetryEvery).Fire()
	}

	closedByPeer(t, conn)

	if unreachable := lazy.expect(t, Unreachable); unreachable.Error == "" {
		t.Errorf("unreachable event %v without the error", unreachable)
	}

	lazy.clock.Next(t, idle)
}

func TestServeEndClosesEverything(t *testing.T) {
	t.Parallel()

	server := newEchoServer(t)
	lazy := serveLazily(t, server.address, server.run, stack.Feed{Changes: nil, Restarts: nil})

	conn := lazy.dial(t)
	lazy.expect(t, Waking)
	echo(t, conn)

	lazy.cancel()

	err, _ := testwait.Receive(t, lazy.served)
	if err != nil {
		t.Fatal(err)
	}

	lazy.served <- err

	testwait.Receive(t, server.stopped)
	closedByPeer(t, conn)

	_, err = Dial(t.Context(), lazy.public)
	if err == nil {
		t.Error("the public port still accepts connections")
	}
}

func TestServeFeedsOnlyARunningPart(t *testing.T) {
	t.Parallel()

	changes := make(chan watch.Batch)
	restarts := make(chan stack.Restart)
	server := newEchoServer(t)
	lazy := serveLazily(t, server.address, server.run, stack.Feed{Changes: changes, Restarts: restarts})

	send(t, changes, watchtest.Batch("app/dropped.php"))

	answered := make(chan struct{})
	send(t, restarts, stack.Restart{Name: partName, Done: answered})
	testwait.Closed(t, answered)

	conn := lazy.dial(t)
	lazy.expect(t, Waking)
	echo(t, conn)

	feed, _ := testwait.Receive(t, server.starts)

	send(t, changes, watchtest.Batch("app/passed.php"))

	batch, _ := testwait.Receive(t, feed.Changes)
	if len(batch.Paths) != 1 || batch.Paths[0] != "app/passed.php" {
		t.Errorf("batch %v, want app/passed.php", batch.Paths)
	}

	forwarded := stack.Restart{Name: partName, Done: make(chan struct{})}
	send(t, restarts, forwarded)

	restart, _ := testwait.Receive(t, feed.Restarts)
	if restart.Done != forwarded.Done {
		t.Error("the restart request was not passed on")
	}
}

func send[T any](t *testing.T, values chan<- T, value T) {
	t.Helper()

	select {
	case values <- value:
	case <-time.After(testwait.Timeout):
		t.Fatalf("nothing received %v within %v", value, testwait.Timeout)
	}
}

func TestFreePortIsFree(t *testing.T) {
	t.Parallel()

	port, err := FreePort(t.Context(), serve.DefaultHost)
	if err != nil {
		t.Fatal(err)
	}

	listener, err := Listen(t.Context(), net.JoinHostPort(serve.DefaultHost, strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}

	_ = listener.Close()
}
