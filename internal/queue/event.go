//go:build unix

package queue

import (
	"strconv"
	"strings"
	"time"

	"github.com/stubbedev/laraveld/internal/queue/scaling"
	"github.com/stubbedev/laraveld/internal/supervise"
)

// EventKind names an event of a worker group.
type EventKind string

const (
	// EventStatus is emitted whenever a group's numbers change.
	EventStatus EventKind = "status"
	// EventWorkerStarted is emitted when a worker was started.
	EventWorkerStarted EventKind = "worker_started"
	// EventWorkerDraining is emitted when a worker was asked to finish its
	// current job and exit.
	EventWorkerDraining EventKind = "worker_draining"
	// EventWorkerExited is emitted when a worker has exited.
	EventWorkerExited EventKind = "worker_exited"
	// EventPaused is emitted when workers crashed too often in a row and no
	// worker is started for Delay.
	EventPaused EventKind = "paused"
)

// Status is a group's numbers at one moment, on the queue connection its
// workers run on. Draining workers count in Workers. Backlog is nil when
// laraveld cannot read the connection's backlog. ProbeError is why the last
// read of the backlog failed, which leaves Backlog at the last read that did
// not; empty when it did not fail.
type Status struct {
	*Backlog

	Connection string       `json:"connection"`
	Scaling    scaling.Mode `json:"scaling"`
	Workers    int          `json:"workers"`
	Draining   int          `json:"draining"`
	ProbeError string       `json:"probe_error,omitempty"`
}

// Backlog is a group's jobs at one moment.
type Backlog struct {
	Pending int64 `json:"pending"`
	Running int64 `json:"running"`
	Delayed int64 `json:"delayed"`
}

// Event is one event of a worker group. Fields that do not apply to Kind are
// zero and omitted from JSON.
type Event struct {
	*Status
	*supervise.Exit

	At    time.Time        `json:"at"`
	Kind  EventKind        `json:"event"`
	Group string           `json:"group"`
	PID   int              `json:"pid,omitempty"`
	Delay supervise.Millis `json:"delay_ms,omitempty"`
}

// String renders e as a status line, such as "queue default: 2 workers
// (1 draining), 37 pending, 2 running, 5 delayed".
func (e Event) String() string {
	var out strings.Builder

	out.WriteString("queue ")
	out.WriteString(e.Group)
	out.WriteString(": ")

	if e.Status != nil {
		e.write(&out)

		return out.String()
	}

	out.WriteString(string(e.Kind))

	if e.PID != 0 {
		out.WriteString(" pid=" + strconv.Itoa(e.PID))
	}

	if e.Exit != nil {
		out.WriteString(" exit_code=" + strconv.Itoa(e.Code) + " uptime=" + e.Uptime.String())

		if e.Error != "" {
			out.WriteString(" error=" + e.Error)
		}
	}

	if e.Delay != 0 {
		out.WriteString(" delay=" + e.Delay.String())
	}

	return out.String()
}

// Idle reports whether the group has no worker and no job to run: only a
// push or a delayed job falling due gives it work. A group whose backlog is
// unknown, or whose last read of it failed, is never idle.
func (s *Status) Idle() bool {
	return s.Workers == 0 && s.Backlog != nil && s.ProbeError == "" && s.Pending == 0 && s.Running == 0
}

func (s *Status) equal(other *Status) bool {
	return other != nil && s.Connection == other.Connection && s.Scaling == other.Scaling &&
		s.Workers == other.Workers && s.ProbeError == other.ProbeError &&
		s.Draining == other.Draining && (s.Backlog == nil) == (other.Backlog == nil) &&
		(s.Backlog == nil || *s.Backlog == *other.Backlog)
}

func (s *Status) write(out *strings.Builder) {
	out.WriteString(strconv.Itoa(s.Workers))
	out.WriteString(" worker")

	if s.Workers != 1 {
		out.WriteString("s")
	}

	if s.Draining > 0 {
		out.WriteString(" (" + strconv.Itoa(s.Draining) + " draining)")
	}

	if s.Backlog == nil {
		out.WriteString(", " + string(s.Scaling))
	} else {
		out.WriteString(", " + strconv.FormatInt(s.Pending, 10) + " pending")
		out.WriteString(", " + strconv.FormatInt(s.Running, 10) + " running")
		out.WriteString(", " + strconv.FormatInt(s.Delayed, 10) + " delayed")
	}

	if s.ProbeError != "" {
		out.WriteString(", probe failed")
	}
}
