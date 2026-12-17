package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/clock/clocktest"
	"github.com/stubbedev/laraveld/internal/testwait"
)

const (
	testDrain    = time.Minute
	drainTool    = "wait"
	initialized  = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	callDrain    = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"` + drainTool + `","arguments":{}}}`
	cancelDrain  = `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`
	initializeV1 = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
		`"capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
)

type drainSession struct {
	clock   *clocktest.Fake
	replies chan *jsonrpc.Response
	ended   chan error
}

// startDrainSession serves handler as the one tool of a session over a
// drainingTransport, sends lines as the client's whole input and closes it.
func startDrainSession(t *testing.T, handler mcp.ToolHandler, lines ...string) drainSession {
	t.Helper()

	stdinReader, stdinWriter := io.Pipe()
	stdoutReader, stdoutWriter := io.Pipe()

	srv := mcp.NewServer(
		&mcp.Implementation{Name: "test", Title: "", Description: "", Version: "1", WebsiteURL: "", Icons: nil},
		nil,
	)
	tool := toolDef{Name: drainTool, Description: "", InputSchema: json.RawMessage(`{"type":"object"}`)}
	srv.AddTool(toolFromDef(tool), handler)

	session := drainSession{
		clock:   clocktest.New(time.Unix(0, 0)),
		replies: make(chan *jsonrpc.Response, len(lines)),
		ended:   make(chan error, 1),
	}

	transport := drainingTransport{
		io:    &mcp.IOTransport{Reader: stdinReader, Writer: unclosedWriter{stdoutWriter}, MaxLineLength: 0},
		clock: session.clock,
		drain: testDrain,
	}

	go func() { session.ended <- srv.Run(t.Context(), transport) }()

	go readReplies(t, stdoutReader, session.replies)

	t.Cleanup(func() { _ = stdoutWriter.Close() })

	go func() {
		_, err := io.WriteString(stdinWriter, strings.Join(lines, "\n")+"\n")
		_ = stdinWriter.CloseWithError(err)
	}()

	return session
}

func readReplies(t *testing.T, stdout io.Reader, replies chan<- *jsonrpc.Response) {
	t.Helper()

	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		message, err := jsonrpc.DecodeMessage(scanner.Bytes())
		if err != nil {
			t.Errorf("decode %s: %v", scanner.Bytes(), err)

			return
		}

		if response, ok := message.(*jsonrpc.Response); ok {
			replies <- response
		}
	}
}

func (s drainSession) reply(t *testing.T, id int64) *jsonrpc.Response {
	t.Helper()

	response, _ := testwait.Receive(t, s.replies)
	if response == nil || response.ID.Raw() != id {
		t.Fatalf("reply = %+v, want the reply to request %d", response, id)
	}

	return response
}

func (s drainSession) noMoreReplies(t *testing.T) {
	t.Helper()

	select {
	case response := <-s.replies:
		t.Fatalf("unexpected reply %+v", response)
	default:
	}
}

func TestDrainEndsTheSessionWhenARequestOutlastsIt(t *testing.T) {
	t.Parallel()

	session := startDrainSession(t, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		<-ctx.Done()

		return nil, context.Cause(ctx)
	}, initializeV1, initialized, callDrain)

	session.reply(t, 1)
	session.clock.Next(t, testDrain).Fire()

	err, _ := testwait.Receive(t, session.ended)
	if !errors.Is(err, errUnanswered) {
		t.Fatalf("session ended with %v, want %v", err, errUnanswered)
	}

	session.noMoreReplies(t)
}

func TestDrainFailsCallsToTheClientOnceStdinCloses(t *testing.T) {
	t.Parallel()

	proceed := make(chan struct{})
	session := startDrainSession(t, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		<-proceed

		_, err := req.Session.ListRoots(ctx, &mcp.ListRootsParams{Meta: nil})
		if err == nil {
			return toCallResult(textResult("roots listed")), nil
		}

		return toCallResult(textResult(err.Error())), nil
	}, initializeV1, initialized, callDrain)

	session.reply(t, 1)
	session.clock.Next(t, testDrain)
	close(proceed)

	reply := session.reply(t, 2)
	if reply.Error != nil || !strings.Contains(string(reply.Result), errPeerGone.Error()) {
		t.Fatalf("tools/call reply = %s (error %v), want the roots call failed with %q",
			reply.Result, reply.Error, errPeerGone)
	}

	err, _ := testwait.Receive(t, session.ended)
	if err != nil {
		t.Fatalf("session ended with %v, want a clean end", err)
	}
}

func TestDrainSkipsTheReplyToACancelledRequest(t *testing.T) {
	t.Parallel()

	session := startDrainSession(t, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		<-ctx.Done()

		return toCallResult(textResult("cancelled")), nil
	}, initializeV1, initialized, callDrain, cancelDrain)

	session.reply(t, 1)

	err, _ := testwait.Receive(t, session.ended)
	if err != nil {
		t.Fatalf("session ended with %v, want a clean end", err)
	}

	session.noMoreReplies(t)
}
