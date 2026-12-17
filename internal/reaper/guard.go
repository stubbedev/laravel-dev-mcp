//go:build unix

package reaper

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

var errClosed = errors.New("reaper: guard closed")

// Launcher starts the watchdog and returns the pipe it reads its lines from.
type Launcher func() (io.WriteCloser, error)

// Guard is laraveld's side of the watchdog: it starts the watchdog the first
// time it is needed and tells it every group laraveld starts and releases.
// Once launching or telling the watchdog fails, every later call fails with
// that error. It is safe for concurrent use.
type Guard struct {
	mu     sync.Mutex
	launch Launcher
	pipe   io.WriteCloser
	failed error
}

// NewGuard returns a Guard that starts its watchdog with launch.
func NewGuard(launch Launcher) *Guard {
	return &Guard{mu: sync.Mutex{}, launch: launch, pipe: nil, failed: nil}
}

// Ready starts the watchdog unless it runs already.
func (g *Guard) Ready() error {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.launched()
}

// Watch starts the watchdog unless it runs already and has it stop the group
// pgid leads should laraveld end without releasing it. A group whose leader
// has already exited is not recorded.
func (g *Guard) Watch(pgid int) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	err := g.launched()
	if err != nil {
		return err
	}

	group, live, err := Identify(pgid)
	if err != nil {
		return fmt.Errorf("record process group %d with the reaper: %w", pgid, err)
	}

	if !live {
		return nil
	}

	return g.send(watchLine(group))
}

// Release tells the watchdog the group pgid is gone; a failure is the error
// of every later call.
func (g *Guard) Release(pgid int) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.failed != nil || g.pipe == nil {
		return
	}

	_ = g.send(releaseLine(pgid))
}

// Close closes the pipe, so the watchdog stops every group still recorded and
// exits, and waits for it; later calls fail.
func (g *Guard) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.failed = errClosed

	if g.pipe == nil {
		return nil
	}

	err := g.pipe.Close()
	g.pipe = nil

	if err != nil {
		return fmt.Errorf("close the reaper: %w", err)
	}

	return nil
}

func (g *Guard) launched() error {
	if g.failed != nil {
		return g.failed
	}

	if g.pipe != nil {
		return nil
	}

	pipe, err := g.launch()
	if err != nil {
		g.failed = fmt.Errorf("start the reaper that stops child processes should laraveld die: %w", err)

		return g.failed
	}

	g.pipe = pipe

	return nil
}

func (g *Guard) send(line string) error {
	_, err := io.WriteString(g.pipe, line)
	if err != nil {
		g.failed = fmt.Errorf("tell the reaper %q: %w", strings.TrimSpace(line), err)
	}

	return g.failed
}
