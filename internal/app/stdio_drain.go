package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/clock"
)

// stdioDrain is how long a stdio session whose client closed stdin still
// waits for the replies to the requests it read: the longest a tool call may
// run, and the shutdown grace to write its reply.
const stdioDrain = toolCallTimeout + shutdownTimeout

var (
	errUnanswered = errors.New("requests left unanswered")
	errPeerGone   = errors.New("the client closed stdin")
)

// drainingTransport is the SDK's IOTransport whose session outlives the end
// of its input until every request it read has been answered, or drain has
// passed. The SDK's own connection ends the session at EOF and refuses the
// replies still being computed (modelcontextprotocol/go-sdk#1061). Delete
// this file once a go-sdk release carries the fix (go-sdk PR #1067).
type drainingTransport struct {
	io    *mcp.IOTransport
	clock clock.Clock
	drain time.Duration
}

func (t drainingTransport) Connect(ctx context.Context) (mcp.Connection, error) { //nolint:ireturn // mcp.Transport
	conn, err := t.io.Connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect the stdio transport: %w", err)
	}

	return &drainingConn{
		Connection: conn,
		clock:      t.clock,
		drain:      t.drain,
		mu:         sync.Mutex{},
		incoming:   map[jsonrpc.ID]bool{},
		outgoing:   map[jsonrpc.ID]bool{},
		dropped:    map[jsonrpc.ID]bool{},
		wake:       make(chan struct{}, 1),
		closeOnce:  sync.Once{},
		closed:     make(chan struct{}),
		end:        nil,
		deadline:   nil,
		stop:       nil,
	}, nil
}

// drainingConn tracks the calls in both directions. Once its input ends, Read
// fails every call the server is still waiting on and returns the read error
// only when every call it read has been answered. A call the client cancelled
// gets no reply, as the MCP specification asks.
type drainingConn struct {
	mcp.Connection

	clock clock.Clock
	drain time.Duration

	mu       sync.Mutex
	incoming map[jsonrpc.ID]bool
	outgoing map[jsonrpc.ID]bool
	dropped  map[jsonrpc.ID]bool
	wake     chan struct{}

	closeOnce sync.Once
	closed    chan struct{}

	end      error
	deadline <-chan time.Time
	stop     func() bool
}

func (c *drainingConn) Read(ctx context.Context) (jsonrpc.Message, error) { //nolint:ireturn // mcp.Connection
	if c.end == nil {
		msg, err := c.Connection.Read(ctx)
		if err == nil {
			c.received(msg)

			return msg, nil
		}

		err = fmt.Errorf("read from the stdio client: %w", err)
		if ctx.Err() != nil || c.isClosed() {
			return nil, err
		}

		c.end = err
		c.deadline, c.stop = c.clock.Timer(c.drain)
	}

	return c.drained(ctx)
}

func (c *drainingConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	if response, ok := msg.(*jsonrpc.Response); ok && c.takeDropped(response.ID) {
		c.update(func() { delete(c.incoming, response.ID) })

		return nil
	}

	request, call := msg.(*jsonrpc.Request)
	call = call && request.IsCall()

	if call {
		c.update(func() { c.outgoing[request.ID] = true })
	}

	err := c.Connection.Write(ctx, msg)

	if call && err != nil {
		c.update(func() { delete(c.outgoing, request.ID) })
	}

	if response, ok := msg.(*jsonrpc.Response); ok {
		c.update(func() { delete(c.incoming, response.ID) })
	}

	if err != nil {
		return fmt.Errorf("write to the stdio client: %w", err)
	}

	return nil
}

func (c *drainingConn) DropResponse(id jsonrpc.ID) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.dropped[id] = true
}

func (c *drainingConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })

	err := c.Connection.Close()
	if err != nil {
		return fmt.Errorf("close the stdio transport: %w", err)
	}

	return nil
}

func (c *drainingConn) drained(ctx context.Context) (jsonrpc.Message, error) { //nolint:ireturn // jsonrpc.Message
	for {
		id, waiting, unanswered := c.pending()
		if waiting {
			return &jsonrpc.Response{
				ID:     id,
				Result: nil,
				Error:  fmt.Errorf("%w: %w", errPeerGone, c.end),
				Extra:  nil,
			}, nil
		}

		if unanswered == 0 {
			c.stop()

			return nil, c.end
		}

		select {
		case <-c.wake:
		case <-c.deadline:
			return nil, fmt.Errorf("%w: %d after stdin closed, waited %v", errUnanswered, unanswered, c.drain)
		case <-c.closed:
			c.stop()

			return nil, c.end
		case <-ctx.Done():
			c.stop()

			return nil, fmt.Errorf("drain the stdio session: %w", ctx.Err())
		}
	}
}

func (c *drainingConn) pending() (jsonrpc.ID, bool, int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for id := range c.outgoing {
		delete(c.outgoing, id)

		return id, true, len(c.incoming)
	}

	return jsonrpc.ID{}, false, len(c.incoming)
}

func (c *drainingConn) received(msg jsonrpc.Message) {
	switch msg := msg.(type) {
	case *jsonrpc.Request:
		if msg.IsCall() {
			c.update(func() { c.incoming[msg.ID] = true })
		}
	case *jsonrpc.Response:
		c.update(func() { delete(c.outgoing, msg.ID) })
	default:
	}
}

func (c *drainingConn) takeDropped(id jsonrpc.ID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	dropped := c.dropped[id]
	delete(c.dropped, id)

	return dropped
}

func (c *drainingConn) update(change func()) {
	c.mu.Lock()
	change()
	c.mu.Unlock()

	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *drainingConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}
