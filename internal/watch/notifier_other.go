//go:build !darwin

package watch

import (
	"fmt"

	"github.com/fsnotify/fsnotify"
)

type fsnotifier struct {
	watcher *fsnotify.Watcher
}

//nolint:ireturn // the platform's notifier is chosen here
func newNotifier(func(Notice)) (notifier, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("fsnotify: %w", err)
	}

	return fsnotifier{watcher: watcher}, nil
}

func (n fsnotifier) Add(dir string) error {
	return n.watcher.Add(dir) //nolint:wrapcheck // the caller wraps it with the directory and the limit hint
}

func (n fsnotifier) Remove(dir string) error {
	return n.watcher.Remove(dir) //nolint:wrapcheck // the caller wraps it with the directory
}

func (n fsnotifier) Events() <-chan fsnotify.Event {
	return n.watcher.Events
}

func (n fsnotifier) Errors() <-chan error {
	return n.watcher.Errors
}

func (n fsnotifier) WatchList() []string {
	return n.watcher.WatchList()
}

func (n fsnotifier) Close() error {
	return n.watcher.Close() //nolint:wrapcheck // the caller joins it into the watch error
}
