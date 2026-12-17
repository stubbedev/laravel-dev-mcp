//go:build unix

package rundir

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
)

// Session is one command's presence in the runtime directory of its app: the
// locks of its parts, its state file, its control socket and its parts' logs.
type Session struct {
	dir      string
	socket   string
	locks    *partLocks
	state    *StateFile
	logs     map[string]*RingLog
	listener net.Listener
	cancel   context.CancelFunc
	served   chan error
}

// Open removes what dead commands left in dir, takes the locks of state's
// parts, and writes the state file, the control socket and an empty log for
// every part. Nothing answers the socket before Serve. When a part is locked
// by another command it returns an error wrapping ErrLocked.
func Open(ctx context.Context, dir string, state State) (*Session, error) {
	_, err := commands(dir)
	if err != nil {
		return nil, err
	}

	locks, err := acquire(dir, state.Names(), state.PID)
	if err != nil {
		return nil, err
	}

	session := &Session{
		dir:      dir,
		socket:   "",
		locks:    locks,
		state:    nil,
		logs:     make(map[string]*RingLog, len(state.Parts)),
		listener: nil,
		cancel:   func() {},
		served:   nil,
	}

	err = session.open(ctx, state)
	if err != nil {
		return nil, errors.Join(err, session.Close())
	}

	return session, nil
}

// Serve answers control requests with handle until Close.
func (s *Session) Serve(ctx context.Context, handle Handler) {
	ctx, s.cancel = context.WithCancel(ctx)
	s.served = make(chan error, 1)

	go func() { s.served <- serve(ctx, s.listener, handle) }()
}

// State is the session's state file.
func (s *Session) State() *StateFile { return s.state }

// Logs are the logs of the session's parts, by part name.
func (s *Session) Logs() map[string]io.Writer {
	logs := make(map[string]io.Writer, len(s.logs))
	for name, log := range s.logs {
		logs[name] = log
	}

	return logs
}

// Close stops answering requests and removes everything the session wrote
// but its parts' logs, which stay until a part of the same name runs again.
func (s *Session) Close() error {
	s.cancel()

	var errs []error

	if s.served != nil {
		errs = append(errs, <-s.served)
	} else if s.listener != nil {
		errs = append(errs, s.listener.Close())
	}

	if s.state != nil {
		errs = append(errs, s.state.remove())
	}

	for _, log := range s.logs {
		errs = append(errs, log.Close())
	}

	errs = append(errs, s.locks.release(), removeEmptyDir(filepath.Join(s.dir, logsDir)), removeEmptyDir(s.dir))

	if s.socket != "" {
		errs = append(errs, removeEmptyDir(filepath.Dir(s.socket)))
	}

	return errors.Join(errs...)
}

func (s *Session) open(ctx context.Context, state State) error {
	for _, name := range state.Names() {
		log, err := openLog(s.dir, name, logFileSize)
		if err != nil {
			return err
		}

		s.logs[name] = log
	}

	var err error

	s.state, err = createStateFile(s.dir, state)
	if err != nil {
		return err
	}

	s.socket, err = socketPath(s.dir, state.PID)
	if err != nil {
		return err
	}

	s.listener, err = listen(ctx, s.socket)

	return err
}
