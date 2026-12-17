//go:build unix

package rundir

import (
	"fmt"
	"os"
	"path/filepath"
)

const (
	watcherPrefix     = "watcher."
	watcherLockSuffix = ".lock"
	watcherLogSuffix  = ".log"
)

// WatcherPlace is where the shared watcher named by a key keeps its files.
type WatcherPlace struct {
	// Socket is the unix socket its subscribers connect to.
	Socket string `json:"socket"`
	// Lock is held by the one watcher serving the socket.
	Lock string `json:"lock"`
	// Log receives the watcher's own output.
	Log string `json:"log"`
}

// Watcher is the place of the shared watcher named key of the app whose
// runtime directory is dir.
func Watcher(dir, key string) (WatcherPlace, error) {
	sockets, err := userSocketRoot().socketDir(dir)
	if err != nil {
		return WatcherPlace{}, err
	}

	socket := filepath.Join(sockets, watcherPrefix+key+socketSuffix)
	if len(socket) > maxSocketPath {
		return WatcherPlace{}, fmt.Errorf("watcher socket %s %w (%d bytes)", socket, errLongPath, maxSocketPath)
	}

	return WatcherPlace{
		Socket: socket,
		Lock:   filepath.Join(dir, watcherPrefix+key+watcherLockSuffix),
		Log:    filepath.Join(dir, watcherPrefix+key+watcherLogSuffix),
	}, nil
}

// LockWatcher takes the lock of the watcher at place without waiting and
// records this process in it; a lock another process holds is ErrLocked.
func LockWatcher(place WatcherPlace) (*os.File, error) {
	return lockPart(place.Lock, os.Getpid())
}

// EnsureSocketDir creates the directory of place's socket, private to this
// user.
func (p WatcherPlace) EnsureSocketDir() error {
	err := os.MkdirAll(filepath.Dir(p.Socket), dirMode)
	if err != nil {
		return fmt.Errorf("create the watcher socket directory: %w", err)
	}

	return nil
}
