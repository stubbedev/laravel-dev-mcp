package netconn

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/testwait"
)

var (
	errBroken  = errors.New("broken")
	errRefused = errors.New("refused")
)

type fakeConn struct {
	id     int
	closed bool
	broken bool
}

func (c *fakeConn) Usable() bool { return !c.broken }

func (c *fakeConn) Close() error {
	c.closed = true

	return nil
}

type dialer struct {
	dialled []*fakeConn
}

func (d *dialer) dial(context.Context) (*fakeConn, error) {
	conn := &fakeConn{id: len(d.dialled), closed: false, broken: false}
	d.dialled = append(d.dialled, conn)

	return conn, nil
}

func idOf(conn *fakeConn) (int, error) { return conn.id, nil }

func refuse(*fakeConn) (int, error) { return 0, errRefused }

func breakOn(id int) func(*fakeConn) (int, error) {
	return func(conn *fakeConn) (int, error) {
		if conn.id == id {
			conn.broken = true

			return 0, errBroken
		}

		return conn.id, nil
	}
}

func TestLazyDialsOnFirstUseAndKeepsTheConnection(t *testing.T) {
	t.Parallel()

	var conns dialer

	lazy := NewLazy(conns.dial)

	if len(conns.dialled) != 0 {
		t.Fatalf("dialled %d before the first call, want none", len(conns.dialled))
	}

	for range 2 {
		got, err := Do(t.Context(), lazy, idOf)
		if err != nil || got != 0 {
			t.Fatalf("Do = %d, %v; want the first connection", got, err)
		}
	}

	if len(conns.dialled) != 1 {
		t.Errorf("dialled %d connections for two calls, want 1", len(conns.dialled))
	}
}

func TestLazyKeepsAConnectionAFailedCallLeavesUsable(t *testing.T) {
	t.Parallel()

	var conns dialer

	lazy := NewLazy(conns.dial)

	for range 2 {
		_, err := Do(t.Context(), lazy, refuse)
		if !errors.Is(err, errRefused) {
			t.Fatalf("Do refused = %v, want its error", err)
		}
	}

	got, err := Do(t.Context(), lazy, idOf)
	if err != nil || got != 0 || len(conns.dialled) != 1 || conns.dialled[0].closed {
		t.Errorf("Do after refused calls = %d, %v after %d dials; want the first connection kept open", got, err,
			len(conns.dialled))
	}
}

func TestLazyRedialsOnceWhenAnOpenConnectionBreaks(t *testing.T) {
	t.Parallel()

	var conns dialer

	lazy := NewLazy(conns.dial)

	_, err := Do(t.Context(), lazy, idOf)
	if err != nil {
		t.Fatal(err)
	}

	got, err := Do(t.Context(), lazy, breakOn(0))
	if err != nil || got != 1 || !conns.dialled[0].closed {
		t.Fatalf("Do failing on the open connection = %d, %v; want it closed and the call run on a new one", got, err)
	}

	got, err = Do(t.Context(), lazy, idOf)
	if err != nil || got != 1 || len(conns.dialled) != 2 {
		t.Errorf("Do after the redial = %d, %v after %d dials; want the new connection kept", got, err,
			len(conns.dialled))
	}
}

func TestLazyFailsWhenANewConnectionFails(t *testing.T) {
	t.Parallel()

	var conns dialer

	lazy := NewLazy(conns.dial)

	_, err := Do(t.Context(), lazy, breakOn(0))
	if !errors.Is(err, errBroken) || len(conns.dialled) != 1 || !conns.dialled[0].closed {
		t.Fatalf("Do failing on a new connection = %v after %d dials; want its error, one dial and it closed",
			err, len(conns.dialled))
	}

	got, err := Do(t.Context(), lazy, idOf)
	if err != nil || got != 1 {
		t.Errorf("Do after a failed call = %d, %v; want a new connection", got, err)
	}
}

func TestLazyCloseClosesTheOpenConnectionOnly(t *testing.T) {
	t.Parallel()

	var conns dialer

	lazy := NewLazy(conns.dial)

	err := lazy.Close()
	if err != nil || len(conns.dialled) != 0 {
		t.Fatalf("Close before any call = %v after %d dials, want nothing done", err, len(conns.dialled))
	}

	_, err = Do(t.Context(), lazy, idOf)
	if err == nil {
		err = lazy.Close()
	}

	if err != nil || !conns.dialled[0].closed {
		t.Errorf("Close = %v, want the open connection closed", err)
	}
}

func pipe(t *testing.T) net.Conn {
	t.Helper()

	client, server := net.Pipe()

	t.Cleanup(func() { _ = errors.Join(client.Close(), server.Close()) })

	return client
}

func wantReadInterrupted(t *testing.T, conn net.Conn) {
	t.Helper()

	done := make(chan error, 1)

	go func() {
		_, err := conn.Read(make([]byte, 1))
		done <- err
	}()

	err, _ := testwait.Receive(t, done)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("read = %v, want os.ErrDeadlineExceeded", err)
	}
}

type deadlineOnlyContext struct {
	deadline time.Time
}

func (c deadlineOnlyContext) Deadline() (time.Time, bool) { return c.deadline, true }

func (deadlineOnlyContext) Done() <-chan struct{} { return nil }

func (deadlineOnlyContext) Err() error { return nil }

func (deadlineOnlyContext) Value(any) any { return nil }

func TestCallEndsAtTheContextsDeadline(t *testing.T) {
	t.Parallel()

	conn := pipe(t)

	ctx := deadlineOnlyContext{deadline: time.Now().Add(10 * time.Millisecond)}

	release, err := Call(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	wantReadInterrupted(t, conn)
}

func TestCallAndWaitEndWhenTheContextIsCancelled(t *testing.T) {
	t.Parallel()

	for name, bound := range map[string]func(context.Context, net.Conn) (func() bool, error){
		"Call": Call,
		"Wait": Wait,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			conn := pipe(t)

			ctx, cancel := context.WithCancel(t.Context())

			release, err := bound(ctx, conn)
			if err != nil {
				t.Fatal(err)
			}
			defer release()

			time.AfterFunc(time.Millisecond, cancel)

			wantReadInterrupted(t, conn)
		})
	}
}

func TestCallRefusesAnEndedContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := Call(ctx, pipe(t))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Call with an ended context = %v, want context.Canceled", err)
	}
}
