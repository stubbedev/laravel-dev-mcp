// Package netconn is what laraveld's protocol clients share about their
// connections to a server: dialling within a bound, bounding each call's I/O
// by its context, and keeping one connection that is made on first use and
// made again once when it breaks.
package netconn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const (
	// IOTimeout bounds one call's reads and writes when its context carries
	// no deadline of its own.
	IOTimeout = 30 * time.Second
	// DialTimeout bounds connecting, so a firewalled port fails fast.
	DialTimeout = 5 * time.Second
)

// Dial connects to addr over network, within DialTimeout and no longer than
// ctx lives.
func Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var dialer net.Dialer

	dialer.Timeout = DialTimeout

	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller names the server it connects to
	}

	return conn, nil
}

// Call bounds conn's I/O for one request and its reply: until ctx's
// deadline, or IOTimeout from now without one, and no longer than ctx lives.
// Calling the returned func ends the binding to ctx.
func Call(ctx context.Context, conn net.Conn) (func() bool, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(IOTimeout)
	}

	return bind(ctx, conn, deadline)
}

// Wait bounds conn's I/O for a wait on the server, which only ctx bounds:
// until ctx's deadline, if it has one, and no longer than ctx lives. Calling
// the returned func ends the binding to ctx.
func Wait(ctx context.Context, conn net.Conn) (func() bool, error) {
	deadline, _ := ctx.Deadline()

	return bind(ctx, conn, deadline)
}

func bind(ctx context.Context, conn net.Conn, deadline time.Time) (func() bool, error) {
	err := ctx.Err()
	if err != nil {
		return nil, fmt.Errorf("the call's context ended: %w", err)
	}

	err = conn.SetDeadline(deadline)
	if err != nil {
		return nil, fmt.Errorf("set the deadline: %w", err)
	}

	return context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) }), nil
}

// Conn is a connection Lazy keeps: it reports whether it still serves calls,
// which a failed call may have left it doing or not.
type Conn interface {
	io.Closer
	Usable() bool
}

// Lazy is one connection to a server, made with dial on first use and made
// again once when a call on it leaves it unusable, as it may have broken
// while it was idle. It is not safe for concurrent use.
type Lazy[C Conn] struct {
	dial func(context.Context) (C, error)
	conn C
	open bool
}

// NewLazy returns the connection dial makes, not made yet.
func NewLazy[C Conn](dial func(context.Context) (C, error)) *Lazy[C] {
	var none C

	return &Lazy[C]{dial: dial, conn: none, open: false}
}

// Do runs call on the open connection, dialling when there is none. A call
// that fails but leaves the connection usable returns its error and keeps
// the connection. When call leaves a connection that was open already
// unusable, the connection is closed and call runs once more on a new one.
// A new connection call leaves unusable is closed, so the next Do dials
// anew.
func Do[C Conn, R any](ctx context.Context, lazy *Lazy[C], call func(C) (R, error)) (R, error) {
	var stale error

	if lazy.open {
		result, err := call(lazy.conn)
		if err == nil || lazy.conn.Usable() {
			return result, err
		}

		stale = errors.Join(err, lazy.Close())
	}

	var none R

	conn, err := lazy.dial(ctx)
	if err != nil {
		return none, errors.Join(stale, err)
	}

	result, err := call(conn)
	if err != nil && !conn.Usable() {
		return none, errors.Join(stale, err, conn.Close())
	}

	lazy.conn, lazy.open = conn, true

	if err != nil {
		return result, errors.Join(stale, err)
	}

	return result, nil
}

// Close closes the connection, if one is open.
func (l *Lazy[C]) Close() error {
	if !l.open {
		return nil
	}

	var none C

	conn := l.conn
	l.conn, l.open = none, false

	return conn.Close() //nolint:wrapcheck // the connection's Close names what it closes
}
