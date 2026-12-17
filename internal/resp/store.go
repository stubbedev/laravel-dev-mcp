package resp

import (
	"context"
	"errors"
	"fmt"
)

// Store is a Redis deployment that keys are read from: a Standalone server
// or a Cluster. It is not safe for concurrent use.
type Store interface {
	// Transact runs cmds, each naming its key as its second word, in
	// MULTI/EXEC transactions, as few as the deployment allows, and returns
	// each command's reply in order. An error reply to any command fails
	// the call.
	Transact(ctx context.Context, cmds [][]string) ([]any, error)
	// Primaries are the servers that hold the keys and publish their
	// keyspace notifications, as they are now.
	Primaries(ctx context.Context) ([]Target, error)
	Close() error
}

// Standalone is one Redis server, reached over one connection that is made
// on first use and made again once when it breaks.
type Standalone struct {
	target Target
	conn   *Conn
}

// transactionCmds is MULTI and EXEC around the commands of a transaction.
const transactionCmds = 2

var errExecReply = errors.New("unexpected reply to EXEC")

// NewStandalone returns the server at target, not connected yet.
func NewStandalone(target Target) *Standalone {
	return &Standalone{target: target, conn: nil}
}

// Transact runs every command in one transaction, pipelined in a single
// round trip, so all replies come from one instant of the server.
func (s *Standalone) Transact(ctx context.Context, cmds [][]string) ([]any, error) {
	if len(cmds) == 0 {
		return []any{}, nil
	}

	replies, err := s.do(ctx, transaction(cmds))
	if err != nil {
		return nil, fmt.Errorf("redis transaction (%s): %w", s.target.Addr, err)
	}

	return execResults(replies, len(cmds))
}

// Primaries is the server itself.
func (s *Standalone) Primaries(context.Context) ([]Target, error) {
	return []Target{s.target}, nil
}

// Close closes the connection, if one is open.
func (s *Standalone) Close() error {
	if s.conn == nil {
		return nil
	}

	err := s.conn.Close()
	s.conn = nil

	return err
}

func (s *Standalone) do(ctx context.Context, cmds [][]string) ([]Reply, error) {
	var stale error

	if s.conn != nil {
		replies, err := s.conn.Do(ctx, cmds...)
		if err == nil {
			return replies, nil
		}

		stale = errors.Join(err, s.Close())
	}

	conn, err := Dial(ctx, s.target)
	if err != nil {
		return nil, errors.Join(stale, err)
	}

	replies, err := conn.Do(ctx, cmds...)
	if err != nil {
		return nil, errors.Join(stale, err, conn.Close())
	}

	s.conn = conn

	return replies, nil
}

func transaction(cmds [][]string) [][]string {
	wrapped := make([][]string, 0, len(cmds)+transactionCmds)
	wrapped = append(wrapped, []string{CommandMulti})
	wrapped = append(wrapped, cmds...)

	return append(wrapped, []string{CommandExec})
}

func execResults(replies []Reply, cmds int) ([]any, error) {
	for _, reply := range replies {
		if reply.Err != nil {
			return nil, reply.Err
		}
	}

	results, isArray := replies[len(replies)-1].Value.([]any)
	if !isArray || len(results) != cmds {
		return nil, fmt.Errorf("%w: %v, want %d replies", errExecReply, replies[len(replies)-1].Value, cmds)
	}

	return results, nil
}
