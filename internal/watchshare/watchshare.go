//go:build unix

// Package watchshare shares one watch of an app's files between every
// laraveld command running for it. The first command to subscribe starts a
// watcher process; every command subscribes to it over a unix socket, and the
// watcher exits once its last subscriber has gone. Commands watching the same
// root with the same rules share one watcher, so the OS holds one set of
// watches however many commands run.
package watchshare

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/watch"
)

const (
	unixNetwork  = "unix"
	keyHexDigits = 16
	retryEvery   = 20 * time.Millisecond
	logTailBytes = 2048
	// SubscribeTimeout bounds how long Subscribe waits for a watcher to
	// accept it, the walk of the app's tree included.
	SubscribeTimeout = 30 * time.Second
)

var (
	errWatcherGone   = errors.New("watchshare: the watcher closed the connection")
	errWatcherFailed = errors.New("watchshare: watching failed")
	errNotReady      = errors.New("watchshare: the watcher did not accept the subscription")
	errWatcherExited = errors.New("watchshare: the watcher exited")
)

// Request is what a watcher watches and where it serves it.
type Request struct {
	Options watch.Options       `json:"options"`
	Place   rundir.WatcherPlace `json:"place"`
}

// Spawner starts a watcher for req that outlives the caller, and returns a
// channel that receives its exit, nil when it exited cleanly.
type Spawner func(req Request) (<-chan error, error)

type frame struct {
	Ready bool     `json:"ready,omitempty"`
	Paths []string `json:"paths,omitempty"`
	Error string   `json:"error,omitempty"`
}

// Key names the watcher of opts: commands whose options are the same share
// it. opts.Root must already be resolved.
func Key(opts watch.Options) string {
	fields := slices.Concat([]string{opts.Root, opts.Debounce.String()}, opts.Include, []string{""}, opts.Exclude)
	sum := sha256.Sum256([]byte(strings.Join(fields, "\x00")))

	return hex.EncodeToString(sum[:])[:keyHexDigits]
}

// Subscribe connects to the watcher of req, starting it with spawn when none
// serves yet, and returns its batches. They are what watch.Start's would be:
// the channel closes when ctx ends, or after a batch carrying Err when
// watching fails or the watcher goes away. Every directory is watched once
// Subscribe returns.
func Subscribe(ctx context.Context, req Request, spawn Spawner) (<-chan watch.Batch, error) {
	waiting, cancel := context.WithTimeout(ctx, SubscribeTimeout)
	defer cancel()

	var exited <-chan error

	for {
		conn, decoder, err := connect(waiting, req.Place.Socket)
		if err == nil {
			return stream(ctx, conn, decoder), nil
		}

		if exited == nil {
			exited, err = spawn(req)
			if err != nil {
				return nil, fmt.Errorf("start the watcher of %s: %w", req.Options.Root, err)
			}
		}

		select {
		case <-waiting.Done():
			return nil, fmt.Errorf("subscribe to the watcher of %s at %s: %w", req.Options.Root, req.Place.Socket,
				waiting.Err())
		case err = <-exited:
			if err != nil {
				return nil, fmt.Errorf("%w: %w%s", errWatcherExited, err, logTail(req.Place.Log))
			}

			exited = nil
		case <-time.After(retryEvery):
		}
	}
}

func connect(ctx context.Context, socket string) (net.Conn, *json.Decoder, error) {
	var dialer net.Dialer

	conn, err := dialer.DialContext(ctx, unixNetwork, socket)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to %s: %w", socket, err)
	}

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	decoder := json.NewDecoder(bufio.NewReader(conn))

	var hello frame

	err = decoder.Decode(&hello)
	if err == nil && !hello.Ready {
		err = errNotReady
	}

	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("subscribe at %s: %w", socket, err), conn.Close())
	}

	return conn, decoder, nil
}

func stream(ctx context.Context, conn net.Conn, decoder *json.Decoder) <-chan watch.Batch {
	out := make(chan watch.Batch, 1)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })

	go func() {
		defer close(out)
		defer stop()

		err := receive(decoder, out)

		if ctx.Err() == nil {
			watch.Deliver(out, watch.Batch{Paths: nil, Err: errors.Join(err, conn.Close())})
		}
	}()

	return out
}

func receive(decoder *json.Decoder, out chan watch.Batch) error {
	for {
		var next frame

		err := decoder.Decode(&next)
		if errors.Is(err, io.EOF) {
			return errWatcherGone
		}

		if err != nil {
			return fmt.Errorf("%w: %w", errWatcherGone, err)
		}

		if next.Error != "" {
			return fmt.Errorf("%w: %s", errWatcherFailed, next.Error)
		}

		watch.Deliver(out, watch.Batch{Paths: next.Paths, Err: nil})
	}
}

func logTail(path string) string {
	file, err := os.Open(path) //nolint:gosec // the watcher's own log in the runtime directory
	if err != nil {
		return ""
	}

	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return ""
	}

	tail := make([]byte, min(info.Size(), logTailBytes))

	_, err = file.ReadAt(tail, info.Size()-int64(len(tail)))
	if err != nil || len(tail) == 0 {
		return ""
	}

	return ": " + string(tail)
}
