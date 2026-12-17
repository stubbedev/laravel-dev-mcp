//go:build unix

package reaper

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
)

var errEmptyArgv = errors.New("reaper: empty argv")

type watchdog struct {
	pipe *os.File
	cmd  *exec.Cmd
}

func (w *watchdog) Write(line []byte) (int, error) {
	n, err := w.pipe.Write(line)
	if err != nil {
		return n, fmt.Errorf("write to the reaper (pid %d): %w", w.cmd.Process.Pid, err)
	}

	return n, nil
}

// Close closes the pipe and waits for the watchdog to exit.
func (w *watchdog) Close() error {
	closeErr := w.pipe.Close()
	if closeErr != nil {
		closeErr = fmt.Errorf("close the pipe to the reaper (pid %d): %w", w.cmd.Process.Pid, closeErr)
	}

	waitErr := w.cmd.Wait()
	if waitErr != nil {
		waitErr = fmt.Errorf("wait for the reaper %q (pid %d): %w", w.cmd.Args, w.cmd.Process.Pid, waitErr)
	}

	return errors.Join(closeErr, waitErr)
}

// Spawn starts argv, which runs Reap on its standard input, as the watchdog:
// in a session of its own, so no terminal signal or hangup reaches it, with
// its standard input the read end of a pipe whose write end only the returned
// WriteCloser holds, and its standard error stderr.
func Spawn(argv []string, stderr *os.File) (io.WriteCloser, error) {
	if len(argv) == 0 {
		return nil, errEmptyArgv
	}

	read, write, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create the pipe to the reaper: %w", err)
	}

	//nolint:gosec,noctx // argv is laraveld's own executable; it ends when the pipe closes, not by a context
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = string(os.PathSeparator)
	cmd.Stdin = read
	cmd.Stderr = stderr
	cmd.SysProcAttr = new(syscall.SysProcAttr)
	cmd.SysProcAttr.Setsid = true

	startErr := cmd.Start()
	closeErr := read.Close()

	if startErr != nil {
		return nil, errors.Join(fmt.Errorf("start the reaper %q: %w", argv, startErr), write.Close())
	}

	spawned := &watchdog{pipe: write, cmd: cmd}

	if closeErr != nil {
		return nil, errors.Join(fmt.Errorf("close the reaper's end of its pipe: %w", closeErr), spawned.Close())
	}

	return spawned, nil
}
