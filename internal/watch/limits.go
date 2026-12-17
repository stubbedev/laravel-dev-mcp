package watch

import (
	"errors"
	"fmt"
	"syscall"
)

var errQueueOverflow = errors.New("inotify event queue overflowed")

type limitHint struct {
	cause error
	hint  string
}

func limitHints() []limitHint {
	return []limitHint{
		{
			cause: syscall.ENOSPC,
			hint: "out of inotify watches: raise fs.inotify.max_user_watches " +
				"(sudo sysctl fs.inotify.max_user_watches=524288)",
		},
		{
			cause: syscall.EMFILE,
			hint: "out of file descriptors: raise the open file limit (ulimit -n), " +
				"and on Linux fs.inotify.max_user_instances",
		},
		{
			cause: errQueueOverflow,
			hint:  "event queue overflowed: raise fs.inotify.max_queued_events",
		},
	}
}

func watchError(action, target string, err error) error {
	for _, limit := range limitHints() {
		if errors.Is(err, limit.cause) {
			return fmt.Errorf("watch: %s %s: %s: %w", action, target, limit.hint, err)
		}
	}

	return fmt.Errorf("watch: %s %s: %w", action, target, err)
}
