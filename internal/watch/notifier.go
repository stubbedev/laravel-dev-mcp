package watch

import "github.com/fsnotify/fsnotify"

type notifier interface {
	Add(dir string) error
	Remove(dir string) error
	Events() <-chan fsnotify.Event
	Errors() <-chan error
	WatchList() []string
	Close() error
}
