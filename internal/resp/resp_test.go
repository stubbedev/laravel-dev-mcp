package resp_test

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/resp"
	"github.com/stubbedev/laraveld/internal/resp/resptest"
)

const dialContextLife = 50 * time.Millisecond

func TestDoPipelinesInOrder(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)

	conn := dialTest(t, srv)

	replies, err := conn.Do(t.Context(), []string{resp.CommandSet, "a", "1"}, []string{resp.CommandLLen, "a"},
		[]string{resp.CommandDBSize})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}

	if len(replies) != 3 {
		t.Fatalf("got %d replies, want 3", len(replies))
	}

	if replies[0].Err != nil || replies[0].Value != "OK" {
		t.Errorf("reply 1 = %+v, want OK", replies[0])
	}

	replyErr, isReply := errors.AsType[*resp.ReplyError](replies[1].Err)
	if !isReply || !strings.HasPrefix(replyErr.Message, "WRONGTYPE") {
		t.Errorf("reply 2 = %+v, want the WRONGTYPE error reply", replies[1])
	}

	if replies[2].Err != nil || replies[2].Value != int64(1) {
		t.Errorf("reply 3 = %+v, want 1", replies[2])
	}

	if got := srv.RoundTrips(); got != 1 {
		t.Errorf("round trips = %d, want 1", got)
	}
}

func testTarget(srv *resptest.Server) resp.Target {
	return resp.Target{Network: resp.NetworkTCP, Addr: srv.Addr(), Username: "", Password: "", DB: 0}
}

func dialTest(t *testing.T, srv *resptest.Server) *resp.Conn {
	t.Helper()

	conn, err := resp.Dial(t.Context(), testTarget(srv))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

func TestConnOutlivesTheDialContext(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)

	dialCtx, cancel := context.WithTimeout(t.Context(), dialContextLife)
	defer cancel()

	conn, err := resp.Dial(dialCtx, testTarget(srv))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	<-dialCtx.Done()

	got, err := conn.Cmd(t.Context(), resp.CommandPing)
	if err != nil || got != "PONG" {
		t.Fatalf("PING after the dial context ended = %v, %v; want PONG", got, err)
	}
}

func TestCancelledCallLeavesTheConnUsable(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	conn := dialTest(t, srv)

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := conn.Cmd(cancelled, resp.CommandPing)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("PING with a cancelled context = %v, want context.Canceled", err)
	}

	got, err := conn.Cmd(t.Context(), resp.CommandPing)
	if err != nil || got != "PONG" {
		t.Fatalf("PING after a cancelled call = %v, %v; want PONG", got, err)
	}
}

func TestConfigGetAndSetThroughCmd(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	conn := dialTest(t, srv)

	_, err := conn.Cmd(t.Context(), resp.CommandConfig, resp.ConfigSet, resp.NotifyKeyspaceEvents, "Kl")
	if err != nil {
		t.Fatalf("CONFIG SET: %v", err)
	}

	got, err := conn.Cmd(t.Context(), resp.CommandConfig, resp.ConfigGet, resp.NotifyKeyspaceEvents)
	if err != nil || !reflect.DeepEqual(got, []any{resp.NotifyKeyspaceEvents, "lK"}) {
		t.Fatalf("CONFIG GET = %v, %v; want the name and lK, as Redis spells Kl", got, err)
	}
}

func TestPSubscribeReceivesMatchingMessages(t *testing.T) {
	t.Parallel()

	pattern := resp.KeyspaceChannel(0) + "queues:*"

	srv := resptest.Start(t)
	srv.SetConfig(resp.NotifyKeyspaceEvents, resp.EventsKeyspace+resp.EventsList)

	sub, err := resp.PSubscribe(t.Context(), testTarget(srv), pattern)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = sub.Close() })

	srv.RPush("cache:x", "ignored")
	srv.RPush("queues:default", "job")

	got, err := sub.Receive(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	want := resp.Message{Pattern: pattern, Channel: resp.KeyspaceChannel(0) + "queues:default", Payload: "rpush"}
	if got != want {
		t.Fatalf("Receive = %+v, want %+v", got, want)
	}
}

func TestReceiveEndsWithItsContext(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)

	sub, err := resp.PSubscribe(t.Context(), testTarget(srv), "*")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = sub.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	timer := time.AfterFunc(dialContextLife, cancel)

	defer timer.Stop()

	_, err = sub.Receive(ctx)
	if err == nil || ctx.Err() == nil {
		t.Fatalf("Receive = %v before its context was cancelled, want an error after", err)
	}
}

func TestIntRefusesAReplyOfAnotherType(t *testing.T) {
	t.Parallel()

	conn := dialTest(t, resptest.Start(t))

	_, err := conn.Int(t.Context(), resp.CommandPing)
	if err == nil || !strings.Contains(err.Error(), resp.CommandPing) {
		t.Fatalf("Int(PING) = %v, want an error naming the command", err)
	}

	size, err := conn.Int(t.Context(), resp.CommandDBSize)
	if err != nil || size != 0 {
		t.Fatalf("Int(DBSIZE) = %d, %v; want 0", size, err)
	}
}

func TestRunIDNamesTheServerWhateverAddressReachesIt(t *testing.T) {
	t.Parallel()

	srv, other := resptest.Start(t), resptest.Start(t)

	for _, addr := range []string{srv.Addr(), net.JoinHostPort("localhost", srv.Port())} {
		target := testTarget(srv)
		target.Addr = addr

		conn, err := resp.Dial(t.Context(), target)
		if err != nil {
			t.Fatal(err)
		}

		id, err := conn.RunID(t.Context())
		if err != nil || id != srv.RunID() {
			t.Errorf("RunID via %s = %q, %v; want %q", addr, id, err, srv.RunID())
		}

		_ = conn.Close()
	}

	if srv.RunID() == other.RunID() {
		t.Errorf("two servers share the run_id %q", srv.RunID())
	}
}

func TestDialConnectsOverAUnixSocket(t *testing.T) {
	t.Parallel()

	srv := resptest.StartUnix(t)

	conn, err := resp.Dial(t.Context(),
		resp.Target{Network: resp.NetworkUnix, Addr: srv.Addr(), Username: "", Password: "", DB: 0})
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.Close() }()

	id, err := conn.RunID(t.Context())
	if err != nil || id != srv.RunID() {
		t.Errorf("RunID over %s = %q, %v; want %q", srv.Addr(), id, err, srv.RunID())
	}
}
