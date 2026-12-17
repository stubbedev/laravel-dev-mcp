package resp

import (
	"context"
	"errors"
	"fmt"

	"github.com/stubbedev/laraveld/internal/netconn"
)

// Message is one message delivered to a pattern subscription.
type Message struct {
	Pattern string
	Channel string
	Payload string
}

// Subscription is a connection in subscribed state. The protocol allows such
// a connection nothing but receiving, so receiving is all it offers. It is not
// safe for concurrent use.
type Subscription struct {
	conn *Conn
}

// The kinds of the replies a pattern subscription receives.
const (
	KindPSubscribe = "psubscribe"
	KindPMessage   = "pmessage"
)

const (
	psubscribeLen = 3
	pmessageLen   = 4
)

var errSubscriptionReply = errors.New("unexpected redis subscription reply")

// PSubscribe connects to target and subscribes to every channel matching the
// glob pattern. It returns once the server has confirmed the subscription, so
// no message published after that is missed.
func PSubscribe(ctx context.Context, target Target, pattern string) (*Subscription, error) {
	conn, err := Dial(ctx, target)
	if err != nil {
		return nil, err
	}

	reply, err := conn.Cmd(ctx, CommandPSubscribe, pattern)
	if err == nil {
		err = confirmPSubscribe(reply, pattern)
	}

	if err != nil {
		return nil, errors.Join(fmt.Errorf("redis psubscribe %q (%s): %w", pattern, target.Addr, err), conn.Close())
	}

	return &Subscription{conn: conn}, nil
}

// Receive waits for the next message until ctx ends. A subscription has no
// idle timeout of its own: only a deadline carried by ctx bounds the wait.
func (s *Subscription) Receive(ctx context.Context) (Message, error) {
	release, err := netconn.Wait(ctx, s.conn.conn)
	if err != nil {
		return Message{}, fmt.Errorf("receive redis message: %w", err)
	}
	defer release()

	reply, err := readReply(s.conn.r)
	if err != nil {
		return Message{}, fmt.Errorf("receive redis message: %w", err)
	}

	return parseMessage(reply)
}

// Close closes the subscription's connection.
func (s *Subscription) Close() error {
	return s.conn.Close()
}

func confirmPSubscribe(reply any, pattern string) error {
	arr, ok := reply.([]any)
	if !ok || len(arr) != psubscribeLen || arr[0] != KindPSubscribe || arr[1] != pattern {
		return fmt.Errorf("%w to %s: %v", errSubscriptionReply, CommandPSubscribe, reply)
	}

	return nil
}

func parseMessage(reply any) (Message, error) {
	arr, ok := reply.([]any)
	if !ok || len(arr) != pmessageLen || arr[0] != KindPMessage {
		return Message{}, fmt.Errorf("%w: %v, want a %s", errSubscriptionReply, reply, KindPMessage)
	}

	fields := make([]string, 0, pmessageLen-1)

	for _, field := range arr[1:] {
		text, isString := field.(string)
		if !isString {
			return Message{}, fmt.Errorf("%w: %v, want strings", errSubscriptionReply, reply)
		}

		fields = append(fields, text)
	}

	return Message{Pattern: fields[0], Channel: fields[1], Payload: fields[2]}, nil
}
