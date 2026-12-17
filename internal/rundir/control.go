//go:build unix

package rundir

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Op is what a control request asks of a running command.
type Op string

// The operations of the control protocol.
const (
	// OpRestart restarts the named parts, every part when none is named.
	OpRestart Op = "restart"
	// OpStop shuts the command down as SIGTERM would.
	OpStop Op = "stop"
)

// Code classifies a failed control request.
type Code string

// The failure codes of the control protocol.
const (
	CodeNotFound   Code = "not_found"
	CodeBadRequest Code = "bad_request"
	CodeTimeout    Code = "timeout"
	CodeFailed     Code = "failed"
)

const (
	socketPrefix = "control."
	socketSuffix = ".sock"
	unixNetwork  = "unix"
	goneEvery    = 50 * time.Millisecond
	// maxSocketPath is the longest socket path every unix accepts, the size
	// of sockaddr_un's sun_path less its terminating NUL.
	maxSocketPath = 103
)

var (
	// ErrBadRequest is a control request the command cannot make sense of.
	ErrBadRequest = errors.New("bad control request")

	errFailed   = errors.New("control request failed")
	errLongPath = errors.New("is longer than a unix socket path may be")
)

func protocolCodes() []codedError {
	return []codedError{
		{code: CodeNotFound, err: ErrUnknownPart},
		{code: CodeBadRequest, err: ErrBadRequest},
		{code: CodeTimeout, err: context.DeadlineExceeded},
		{code: CodeFailed, err: errFailed},
	}
}

type codedError struct {
	code Code
	err  error
}

// Request is one control request: one JSON object on one line.
type Request struct {
	Op    Op       `json:"op"`
	Names []string `json:"names,omitempty"`
}

// RequestError is why a control request failed.
type RequestError struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
}

// Error is the failure's message.
func (e *RequestError) Error() string { return e.Message }

// Unwrap is the error of the failure's code: ErrUnknownPart for
// CodeNotFound, ErrBadRequest for CodeBadRequest, context.DeadlineExceeded
// for CodeTimeout.
func (e *RequestError) Unwrap() error {
	codes := protocolCodes()

	found := slices.IndexFunc(codes, func(c codedError) bool { return c.code == e.Code })
	if found < 0 {
		return errFailed
	}

	return codes[found].err
}

// Response answers one Request: one JSON object on one line.
type Response struct {
	OK    bool          `json:"ok,omitempty"`
	Parts []Part        `json:"parts,omitempty"`
	Error *RequestError `json:"error,omitempty"`
}

// Failed is the response to a request that failed with err, with the code
// of the first error of the protocol err wraps.
func Failed(err error) Response {
	codes := protocolCodes()

	code := CodeFailed
	if found := slices.IndexFunc(codes, func(c codedError) bool { return errors.Is(err, c.err) }); found >= 0 {
		code = codes[found].code
	}

	return Response{OK: false, Parts: nil, Error: &RequestError{Code: code, Message: err.Error()}}
}

// Handler answers control requests.
type Handler func(ctx context.Context, req Request) Response

func listen(ctx context.Context, path string) (net.Listener, error) {
	err := os.Mkdir(filepath.Dir(path), dirMode)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("create the control socket directory %s: %w", filepath.Dir(path), err)
	}

	err = removeFile(path)
	if err != nil {
		return nil, err
	}

	listener, err := new(net.ListenConfig).Listen(ctx, unixNetwork, path)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}

	err = os.Chmod(path, fileMode)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("restrict %s: %w", path, err), listener.Close())
	}

	return listener, nil
}

func serve(ctx context.Context, listener net.Listener, handle Handler) error {
	var conns sync.WaitGroup

	defer conns.Wait()

	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()

	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}

			return fmt.Errorf("accept control connections: %w", err)
		}

		conns.Go(func() { serveConn(ctx, conn, handle) })
	}
}

func serveConn(ctx context.Context, conn net.Conn, handle Handler) {
	closeConn := closeOnDone(ctx, conn)
	defer closeConn()

	decoder := json.NewDecoder(conn)
	encoder := json.NewEncoder(conn)

	for {
		var req Request

		err := decoder.Decode(&req)
		if errors.Is(err, io.EOF) || ctx.Err() != nil {
			return
		}

		resp := Failed(fmt.Errorf("%w: %w", ErrBadRequest, err))
		if err == nil {
			resp = handle(ctx, req)
		}

		if encoder.Encode(resp) != nil || err != nil {
			return
		}
	}
}

// closeOnDone closes conn once ctx ends; the returned func closes it at
// once and stops watching ctx.
func closeOnDone(ctx context.Context, conn net.Conn) func() {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })

	return func() {
		stop()

		_ = conn.Close()
	}
}

// call sends req to the control socket of the command pid of the runtime
// directory dir and returns the answer; a failed request is an error wrapping
// the *RequestError.
func call(ctx context.Context, dir string, pid int, req Request) ([]Part, error) {
	path, err := socketPath(dir, pid)
	if err != nil {
		return nil, err
	}

	conn, err := new(net.Dialer).DialContext(ctx, unixNetwork, path)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", path, err)
	}

	closeConn := closeOnDone(ctx, conn)
	defer closeConn()

	err = json.NewEncoder(conn).Encode(req)
	if err != nil {
		return nil, fmt.Errorf("send %s to %s: %w", req.Op, path, err)
	}

	var resp Response

	err = json.NewDecoder(conn).Decode(&resp)
	if err != nil {
		return nil, fmt.Errorf("read the answer to %s from %s: %w", req.Op, path, errors.Join(ctx.Err(), err))
	}

	if resp.Error != nil {
		return nil, fmt.Errorf("%s: %w", req.Op, resp.Error)
	}

	return resp.Parts, nil
}

// Restart asks the commands running parts of the app at dir to restart the
// parts in names, every part when names is empty, and returns their states
// once they run again.
func Restart(ctx context.Context, dir string, names []string) ([]Part, error) {
	states, err := running(dir)
	if err != nil {
		return nil, err
	}

	owned := make([][]string, len(states))

	for _, name := range names {
		owner := slices.IndexFunc(states, func(state State) bool { return state.index(name) >= 0 })
		if owner < 0 {
			return nil, unknownPart(name, namesOf(states))
		}

		owned[owner] = append(owned[owner], name)
	}

	var parts []Part

	for owner, state := range states {
		if len(names) > 0 && len(owned[owner]) == 0 {
			continue
		}

		restarted, err := call(ctx, dir, state.PID, Request{Op: OpRestart, Names: owned[owner]})
		if err != nil {
			return nil, err
		}

		parts = append(parts, restarted...)
	}

	return parts, nil
}

// Stop asks every command running parts of the app at dir to shut down and
// waits until each has.
func Stop(ctx context.Context, dir string) error {
	states, err := running(dir)
	if err != nil {
		return err
	}

	for _, state := range states {
		_, err = call(ctx, dir, state.PID, Request{Op: OpStop, Names: nil})
		if err != nil {
			return err
		}
	}

	ticker := time.NewTicker(goneEvery)
	defer ticker.Stop()

	for _, state := range states {
		for {
			_, err := os.Stat(statePath(dir, state.PID))
			if errors.Is(err, fs.ErrNotExist) {
				break
			}

			if err != nil {
				return fmt.Errorf("wait for pid %d to stop: %w", state.PID, err)
			}

			select {
			case <-ctx.Done():
				return fmt.Errorf("wait for pid %d to stop: %w", state.PID, ctx.Err())
			case <-ticker.C:
			}
		}
	}

	return nil
}

func running(dir string) ([]State, error) {
	states, err := commands(dir)
	if err != nil {
		return nil, err
	}

	if len(states) == 0 {
		return nil, ErrNotRunning
	}

	return states, nil
}
