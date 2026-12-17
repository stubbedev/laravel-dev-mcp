//go:build unix

package rundir

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/stubbedev/laraveld/internal/queue/scaling"
)

// Phase is where a part is in its lifecycle.
type Phase string

// The phases of a part.
const (
	// PhaseStarting is a part that has not started yet, or whose process
	// exited and has not been started again.
	PhaseStarting Phase = "starting"
	// PhaseRunning is a part that runs.
	PhaseRunning Phase = "running"
	// PhaseBackoff is a part that crashed and waits to be started again.
	PhaseBackoff Phase = "backoff"
	// PhaseGaveUp is a part that crashed too often and waits for a change or
	// a restart.
	PhaseGaveUp Phase = "gave_up"
	// PhaseStopped is a part that was stopped.
	PhaseStopped Phase = "stopped"
	// PhaseIdle is a lazy part that does not run and waits for a connection
	// on its port, which laraveld holds and which starts it.
	PhaseIdle Phase = "idle"
)

// Up says whether a part in phase p serves: it runs, or it is idle, so its
// port accepts connections.
func (p Phase) Up() bool { return p == PhaseRunning || p == PhaseIdle }

const (
	stateFilePrefix = "state."
	stateFileSuffix = ".json"
)

var (
	// ErrNotRunning is an app no laraveld command runs a part of.
	ErrNotRunning = errors.New("nothing runs for this app")
	// ErrUnknownPart is a part name no running command owns.
	ErrUnknownPart = errors.New("no such part")
)

// QueueCounts are the numbers of a queue group's part, on the queue
// connection Connection. QueueBacklog is nil when laraveld cannot read the
// backlog of the group's connection. ProbeError is why the last read of the
// backlog failed, which leaves QueueBacklog at the last read that did not;
// empty when it did not fail.
type QueueCounts struct {
	*QueueBacklog

	Connection string       `json:"connection"`
	Scaling    scaling.Mode `json:"scaling"`
	Workers    int          `json:"workers"`
	Draining   int          `json:"draining"`
	ProbeError string       `json:"probe_error,omitempty"`
}

// QueueBacklog is the jobs of a queue group.
type QueueBacklog struct {
	Pending  int64 `json:"pending"`
	Reserved int64 `json:"reserved"`
	Delayed  int64 `json:"delayed"`
}

// Part is the state of one part. Fields that do not apply to the part or its
// phase are zero and omitted from JSON.
type Part struct {
	*QueueCounts

	Name              string    `json:"name"`
	State             Phase     `json:"state"`
	PID               int       `json:"pid,omitempty"`
	Host              string    `json:"host,omitempty"`
	Port              int       `json:"port,omitempty"`
	URL               string    `json:"url,omitempty"`
	Profile           string    `json:"profile,omitempty"`
	Restarts          int       `json:"restarts,omitempty"`
	LastRestartAt     time.Time `json:"last_restart_at,omitzero"`
	LastRestartReason string    `json:"last_restart_reason,omitempty"`
	Reloads           int       `json:"reloads,omitempty"`
	LastReloadAt      time.Time `json:"last_reload_at,omitzero"`
	LastReloadReason  string    `json:"last_reload_reason,omitempty"`
	LastReloadError   string    `json:"last_reload_error,omitempty"`
	ExitCode          *int      `json:"exit_code,omitempty"`
	NextStartAt       time.Time `json:"next_start_at,omitzero"`
	Error             string    `json:"error,omitempty"`
}

// Starting is the part called name before it first starts.
func Starting(name string) Part {
	return Part{
		QueueCounts:       nil,
		Name:              name,
		State:             PhaseStarting,
		PID:               0,
		Host:              "",
		Port:              0,
		URL:               "",
		Profile:           "",
		Restarts:          0,
		LastRestartAt:     time.Time{},
		LastRestartReason: "",
		Reloads:           0,
		LastReloadAt:      time.Time{},
		LastReloadReason:  "",
		LastReloadError:   "",
		ExitCode:          nil,
		NextStartAt:       time.Time{},
		Error:             "",
	}
}

// Start is p once its process pid started.
func (p Part) Start(pid int) Part {
	p.State, p.PID, p.ExitCode, p.NextStartAt, p.Error = PhaseRunning, pid, nil, time.Time{}, ""

	return p
}

// Restart is p once its process pid started again at at, for reason.
func (p Part) Restart(pid int, at time.Time, reason string) Part {
	p = p.Start(pid)
	p.Restarts++
	p.LastRestartAt, p.LastRestartReason = at, reason

	return p
}

// Reload is p once its running server was reloaded in place at at, for
// reason.
func (p Part) Reload(at time.Time, reason string) Part {
	p.Reloads++
	p.LastReloadAt, p.LastReloadReason, p.LastReloadError = at, reason, ""

	return p
}

// FailReload is p once reloading its running server at at, for reason,
// failed with err.
func (p Part) FailReload(at time.Time, reason, err string) Part {
	p.LastReloadAt, p.LastReloadReason, p.LastReloadError = at, reason, err

	return p
}

// Exit is p once its process exited with code.
func (p Part) Exit(code int) Part {
	p.State, p.PID, p.ExitCode = PhaseStarting, 0, &code

	return p
}

// Backoff is p waiting to be started again at until.
func (p Part) Backoff(until time.Time) Part {
	p.State, p.NextStartAt = PhaseBackoff, until

	return p
}

// GiveUp is p once it stopped trying, for reason.
func (p Part) GiveUp(reason string) Part {
	p.State, p.PID, p.NextStartAt, p.Error = PhaseGaveUp, 0, time.Time{}, reason

	return p
}

// Stop is p once it was stopped.
func (p Part) Stop() Part {
	p.State, p.PID, p.NextStartAt = PhaseStopped, 0, time.Time{}

	return p
}

// Idle is the lazy part p waiting for a connection, after a run that ended
// with err, empty when it did not fail.
func (p Part) Idle(err string) Part {
	p.State, p.PID, p.NextStartAt, p.Error = PhaseIdle, 0, time.Time{}, err

	return p
}

// Wake is the lazy part p once a connection started it.
func (p Part) Wake() Part {
	p.State = PhaseStarting

	return p
}

// Measure is the queue group's part p with counts.
func (p Part) Measure(counts QueueCounts) Part {
	p.State, p.QueueCounts = PhaseRunning, &counts

	return p
}

// Address is where the part listens, or "" when it does not.
func (p Part) Address() string {
	if p.Port == 0 {
		return ""
	}

	return net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
}

// State is what one command runs for an app.
type State struct {
	Root      string    `json:"root"`
	PID       int       `json:"pid"`
	Command   string    `json:"command"`
	StartedAt time.Time `json:"started_at"`
	Parts     []Part    `json:"parts"`
}

// Names are the names of s's parts, in order.
func (s State) Names() []string {
	names := make([]string, len(s.Parts))
	for i, part := range s.Parts {
		names[i] = part.Name
	}

	return names
}

// Find returns the part named name.
func (s State) Find(name string) (Part, bool) {
	var part Part

	found := s.index(name)
	if found < 0 {
		return part, false
	}

	return s.Parts[found], true
}

// Missing wraps ErrUnknownPart for the first of names that s has no part
// of; nil when it has them all.
func (s State) Missing(names []string) error {
	for _, name := range names {
		if s.index(name) < 0 {
			return unknownPart(name, s.Names())
		}
	}

	return nil
}

func (s State) index(name string) int {
	return slices.IndexFunc(s.Parts, func(part Part) bool { return part.Name == name })
}

func (s State) with(name string, change func(Part) Part) (State, error) {
	found := s.index(name)
	if found < 0 {
		return s, unknownPart(name, s.Names())
	}

	s.Parts = slices.Clone(s.Parts)
	s.Parts[found] = change(s.Parts[found])

	return s, nil
}

func unknownPart(name string, parts []string) error {
	return fmt.Errorf("%w %q; parts: %s", ErrUnknownPart, name, strings.Join(parts, ", "))
}

// Status is what runs for one app: the state of every command running parts
// of it, oldest first.
type Status struct {
	Root     string  `json:"root"`
	Running  bool    `json:"running"`
	Commands []State `json:"commands,omitempty"`
}

// Parts are the parts of every command, in order.
func (s Status) Parts() []Part {
	var parts []Part
	for _, state := range s.Commands {
		parts = append(parts, state.Parts...)
	}

	return parts
}

// Names are the names of every command's parts, in order.
func (s Status) Names() []string { return namesOf(s.Commands) }

func namesOf(states []State) []string {
	var names []string
	for _, state := range states {
		names = append(names, state.Names()...)
	}

	return names
}

// ReadStatus reads what runs for the app at root, whose runtime directory is
// dir, as commands does.
func ReadStatus(dir, root string) (Status, error) {
	states, err := commands(dir)
	if err != nil {
		return Status{}, err
	}

	return Status{Root: root, Running: len(states) > 0, Commands: states}, nil
}

// commands reads the state of every command running parts of the app of dir,
// oldest first, after removing what commands that died left behind. A
// missing dir runs nothing.
func commands(dir string) ([]State, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read the runtime directory: %w", err)
	}

	var states []State

	for _, entry := range entries {
		if !isStateFile(entry.Name()) {
			continue
		}

		state, live, err := readOwner(dir, entry.Name())
		if err != nil {
			return nil, err
		}

		if live {
			states = append(states, state)
		}
	}

	slices.SortFunc(states, func(a, b State) int {
		return cmp.Or(a.StartedAt.Compare(b.StartedAt), cmp.Compare(a.PID, b.PID))
	})

	return states, nil
}

func readOwner(dir, name string) (State, bool, error) {
	var state State

	path := filepath.Join(dir, name)

	raw, err := os.ReadFile(path) //nolint:gosec // G304: our own runtime file
	if errors.Is(err, fs.ErrNotExist) {
		return state, false, nil
	}

	if err != nil {
		return state, false, fmt.Errorf("read %s: %w", path, err)
	}

	err = json.Unmarshal(raw, &state)
	if err != nil {
		return state, false, fmt.Errorf("parse %s: %w", path, err)
	}

	stale, err := isStale(dir, state)
	if err != nil || !stale {
		return state, err == nil, err
	}

	return state, false, errors.Join(removeFile(path), removeSocket(dir, state.PID))
}

func removeSocket(dir string, pid int) error {
	path, err := socketPath(dir, pid)
	if err != nil {
		return err
	}

	return removeFile(path)
}

func isStale(dir string, state State) (bool, error) {
	err := syscall.Kill(state.PID, 0)
	if !errors.Is(err, syscall.ESRCH) {
		return false, nil
	}

	for _, name := range state.Names() {
		free, err := lockFree(lockPath(dir, name))
		if err != nil || !free {
			return false, err
		}
	}

	return true, nil
}

func statePath(dir string, pid int) string {
	return filepath.Join(dir, pidFileName(stateFilePrefix, pid, stateFileSuffix))
}

func isStateFile(name string) bool {
	_, ok := pidOfFileName(name, stateFilePrefix, stateFileSuffix)

	return ok
}

func pidFileName(prefix string, pid int, suffix string) string {
	return prefix + strconv.Itoa(pid) + suffix
}

func pidOfFileName(name, prefix, suffix string) (int, bool) {
	digits, hasPrefix := strings.CutPrefix(name, prefix)
	digits, hasSuffix := strings.CutSuffix(digits, suffix)
	pid, err := strconv.Atoi(digits)

	return pid, hasPrefix && hasSuffix && err == nil && pid > 0
}
