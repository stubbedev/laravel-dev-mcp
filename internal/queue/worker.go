//go:build unix

package queue

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Seconds is a whole number of seconds, the unit queue:work takes.
type Seconds int

const (
	workCommand            = "queue:work"
	frankenPHPBinary       = "frankenphp"
	godebugKey             = "GODEBUG"
	godebugSeparator       = ","
	asyncPreemptOff        = "asyncpreemptoff"
	asyncPreemptOffSetting = asyncPreemptOff + "=1"
	queueSeparator         = ","
)

var errFractionalSeconds = errors.New("not a whole number of seconds")

func wholeSeconds(d time.Duration) (Seconds, error) {
	if d%time.Second != 0 {
		return 0, fmt.Errorf("%v: %w", d, errFractionalSeconds)
	}

	return Seconds(d / time.Second), nil
}

// Workers is how every group's workers are started: Command followed by
// queue:work on Connection, in the app environment EnvName (empty: the app's
// own .env). Its --max-time, passed for a group with a max time, needs
// Laravel 8.0; its other options are older.
type Workers struct {
	// Command is what queue:work is appended to, such as php artisan; it
	// must not be empty.
	Command    []string
	Connection Connection
	EnvName    string
}

func option(name, value string) string { return "--" + name + "=" + value }

// Env is the environment of a worker started from environ. A FrankenPHP
// worker gets asyncpreemptoff=1 in GODEBUG unless that key is already set:
// otherwise Go's preemption signals keep waking the thread parked in PHP and
// an idle worker burns a core.
func (w Workers) Env(environ []string) []string {
	if filepath.Base(w.Command[0]) != frankenPHPBinary {
		return environ
	}

	prefix := godebugKey + "="

	last := lastIndexWithPrefix(environ, prefix)
	if last < 0 {
		return append(slices.Clip(environ), prefix+asyncPreemptOffSetting)
	}

	value := strings.TrimPrefix(environ[last], prefix)
	if hasGodebugKey(value, asyncPreemptOff) {
		return environ
	}

	out := slices.Clone(environ)

	out[last] = prefix + asyncPreemptOffSetting
	if value != "" {
		out[last] = prefix + value + godebugSeparator + asyncPreemptOffSetting
	}

	return out
}

// argv is the command line of a new worker of group, given the depths of
// its queues.
func (w Workers) argv(group Group, depths []Depth) []string {
	queues := w.Connection.spec.workerQueues(group.queues, depths)

	argv := slices.Concat(w.Command, []string{
		workCommand,
		w.Connection.name,
		option("queue", strings.Join(queues, queueSeparator)),
		option("sleep", strconv.Itoa(int(group.sleep))),
		option("tries", strconv.Itoa(group.tries)),
		option("timeout", strconv.Itoa(int(group.timeout))),
		option("memory", strconv.Itoa(group.memory)),
	})

	if group.maxTime > 0 {
		argv = append(argv, option("max-time", strconv.Itoa(int(group.maxTime))))
	}

	if w.EnvName != "" {
		argv = append(argv, option("env", w.EnvName))
	}

	return argv
}

func lastIndexWithPrefix(entries []string, prefix string) int {
	for i, entry := range slices.Backward(entries) {
		if strings.HasPrefix(entry, prefix) {
			return i
		}
	}

	return -1
}

func hasGodebugKey(value, key string) bool {
	for setting := range strings.SplitSeq(value, godebugSeparator) {
		name, _, _ := strings.Cut(setting, "=")
		if strings.TrimSpace(name) == key {
			return true
		}
	}

	return false
}

func allQueues(queues []string, _ []Depth) []string { return queues }

// pendingQueues is the queues that have jobs to take, in priority order; all
// of them when none has.
func pendingQueues(queues []string, depths []Depth) []string {
	var pending []string

	for _, depth := range depths {
		if depth.Pending > 0 {
			pending = append(pending, depth.Queue)
		}
	}

	if len(pending) == 0 {
		return queues
	}

	return pending
}
