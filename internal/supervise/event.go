//go:build unix

package supervise

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// Kind names a lifecycle event of a supervised process.
type Kind string

const (
	// Started is emitted once the process has been started for the first time.
	Started Kind = "started"
	// Restarted is emitted once the process has been started again; Reason
	// says why.
	Restarted Kind = "restarted"
	// Exited is emitted when the process exited by itself.
	Exited Kind = "exited"
	// Backoff is emitted when a crashed process is restarted after Delay.
	Backoff Kind = "backoff"
	// GaveUp is emitted when the process crashed too often in a row to be
	// restarted before the next change.
	GaveUp Kind = "gave_up"
	// Stopped is emitted once, when Run returns.
	Stopped Kind = "stopped"
	// Reloaded is emitted when a running server was reloaded in place; Reason
	// says why.
	Reloaded Kind = "reloaded"
	// ReloadFailed is emitted when reloading a running server failed;
	// ReloadError says how, and Reason why it was reloaded.
	ReloadFailed Kind = "reload_failed"
)

// Reason says why a process was restarted.
type Reason string

const (
	// ReasonChange is a batch of changed files.
	ReasonChange Reason = "change"
	// ReasonExit is an exit after the process had been up long enough to be
	// considered healthy.
	ReasonExit Reason = "exit"
	// ReasonRetry is the end of a backoff after a crash.
	ReasonRetry Reason = "retry"
	// ReasonRequest is a request to restart, as `laraveld restart` sends.
	ReasonRequest Reason = "request"
)

const (
	decimalBase      = 10
	maxReportedPaths = 5
)

// Millis is a duration that encodes to JSON as whole milliseconds.
type Millis time.Duration

// MarshalJSON encodes m as an integer number of milliseconds.
func (m Millis) MarshalJSON() ([]byte, error) {
	return strconv.AppendInt(nil, time.Duration(m).Milliseconds(), decimalBase), nil
}

// String formats m like time.Duration.
func (m Millis) String() string {
	return time.Duration(m).String()
}

// Exit describes how a process ended by itself.
type Exit struct {
	// Code is the exit code, 128+signal when a signal ended the process.
	Code int `json:"exit_code"`
	// Uptime is how long the process ran.
	Uptime Millis `json:"uptime_ms"`
	// Error is what went wrong while waiting for the process other than a
	// non-zero exit, such as output cut off by a lingering descendant.
	Error string `json:"error,omitempty"`
}

// Ended is a process that has exited, as Exit reads it.
type Ended interface {
	ExitCode() int
	Err() error
}

// ExitOf is how proc ended after running for uptime.
func ExitOf(proc Ended, uptime time.Duration) *Exit {
	return &Exit{Code: proc.ExitCode(), Uptime: Millis(uptime), Error: ErrorText(proc.Err())}
}

// ErrorText is err's message as an event carries it: empty for nil.
func ErrorText(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}

// Event is one lifecycle event of a supervised process. Fields that do not
// apply to Kind are zero and omitted from JSON.
type Event struct {
	*Exit

	At          time.Time `json:"at"`
	Kind        Kind      `json:"event"`
	Name        string    `json:"name"`
	PID         int       `json:"pid,omitempty"`
	Reason      Reason    `json:"reason,omitempty"`
	Paths       []string  `json:"paths,omitempty"`
	Delay       Millis    `json:"delay_ms,omitempty"`
	Crashes     int       `json:"crashes,omitempty"`
	ReloadError string    `json:"reload_error,omitempty"`
	Stderr      []string  `json:"stderr,omitempty"`
}

// NewEvent is the event of kind of the process called name at at, without
// any of the fields that depend on the kind.
func NewEvent(at time.Time, kind Kind, name string) Event {
	return Event{
		Exit:        nil,
		At:          at.UTC(),
		Kind:        kind,
		Name:        name,
		PID:         0,
		Reason:      "",
		Paths:       nil,
		Delay:       0,
		Crashes:     0,
		ReloadError: "",
		Stderr:      nil,
	}
}

// Because is e caused by reason: for ReasonChange, the changed paths, of which
// it keeps the first few.
func (e Event) Because(reason Reason, paths []string) Event {
	e.Reason = reason
	e.Paths = slices.Clone(paths[:min(len(paths), maxReportedPaths)])

	return e
}

// Cause is why e happened as a status line or state file names it: the
// changed paths for ReasonChange, else the reason.
func (e Event) Cause() string {
	if e.Reason == ReasonChange {
		return strings.Join(e.Paths, ", ")
	}

	return string(e.Reason)
}

// String renders e as a status line, followed by one indented line per
// captured stderr line.
func (e Event) String() string {
	var out strings.Builder

	out.WriteString(e.Name)
	out.WriteString(": ")
	out.WriteString(string(e.Kind))

	field := func(key, value string) {
		if value == "" {
			return
		}

		out.WriteByte(' ')
		out.WriteString(key)
		out.WriteByte('=')
		out.WriteString(value)
	}

	field("pid", nonZero(e.PID))
	field("reason", string(e.Reason))
	field("paths", strings.Join(e.Paths, ","))

	if e.Exit != nil {
		field("exit_code", strconv.Itoa(e.Code))
		field("uptime", e.Uptime.String())
		field("error", e.Error)
	}

	if e.Delay != 0 {
		field("delay", e.Delay.String())
	}

	field("crashes", nonZero(e.Crashes))
	field("reload_error", e.ReloadError)

	for _, line := range e.Stderr {
		out.WriteString("\n  | ")
		out.WriteString(line)
	}

	return out.String()
}

func nonZero(n int) string {
	if n == 0 {
		return ""
	}

	return strconv.Itoa(n)
}
