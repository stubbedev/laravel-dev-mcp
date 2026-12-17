// Package stack decides which parts of an app's local stack run, and runs
// them together: each part on its own, restarted on the next change after it
// gives up, all stopped when the stack stops.
package stack

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/ws"
)

// The names of the built-in parts.
const (
	ServeName = "serve"
	QueueName = "queue"
	WSName    = "ws"
	ViteName  = "vite"

	nameSeparator = ":"
	packageJSON   = "package.json"
	devScript     = "dev"
)

var (
	// ErrUnknownPart is a name --only or --except gives that selects no part.
	ErrUnknownPart = errors.New("unknown part")

	errBuiltInName = errors.New("names a built-in part")
)

// Kind is what runs a part.
type Kind int

// The kinds of parts.
const (
	// Serve is the app's web server.
	Serve Kind = iota
	// Queue is one autoscaled queue group.
	Queue
	// WebSocket is the websocket server.
	WebSocket
	// Process is a command of the processes in laraveld.yaml, or the asset
	// dev server.
	Process
)

// Part is one named piece of the stack.
type Part struct {
	// Name identifies the part in output and in --only and --except.
	Name string
	Kind Kind
	// Watch says whether the part reacts to the app's file changes.
	Watch bool
	// Group is the queue group of a Queue part.
	Group string
	// Process is the command of a Process part.
	Process devconfig.Process
	// WS is the websocket server of a WebSocket part.
	WS ws.Choice
}

// Plan decides what runs for the app: serve always; one queue:<group> part
// per queue group unless the queue connection is unset or its driver runs
// no worker, as queue.Resolve tells, and for a failover connection one
// queue:<group>:<connection> per connection it lists that runs workers; ws
// when the app has a websocket server; each of cfg.Processes; and vite, the
// package.json dev script run with the package manager of the lockfile, unless
// processes.vite replaces it. serve, queue and ws are reserved whatever the
// app has: a process named like one of them, or <name>:<anything>, is an
// error, since --only and --except would select it with the built-in part.
// only keeps the parts it names, except drops
// them; a name also selects the parts named <name>:<anything>, so queue
// selects every group. A name that selects nothing wraps ErrUnknownPart.
// When groups holds an error, or the queue connection does not resolve, Plan
// fails with it if the plan would run the queue or only or except names a
// queue group. Plan reports every error it
// finds together, an unknown name also when detection failed, unless the
// name could select the part detection failed on.
func Plan(
	project *laravel.Project,
	cfg devconfig.Config,
	groups queue.DetectedGroups,
	only, except []string,
) ([]Part, error) {
	queued, queueErr := queueParts(project, groups)
	if !runsQueue(queued, only, except) {
		queueErr = nil
	}

	parts, detectErr := detect(project, cfg, queued)
	selected, selectErr := selectParts(parts, only, except)

	err := errors.Join(queueErr, detectErr, selectErr)
	if err != nil {
		return nil, err
	}

	return selected, nil
}

func runsQueue(queued []Part, only, except []string) bool {
	return slices.ContainsFunc(slices.Concat(only, except), IsQueuePart) ||
		slices.ContainsFunc(queued, func(part Part) bool { return part.keptBy(only, except) })
}

// Inherits says whether p runs with the variable key of laraveld's
// environment. serve.PortVar is the app's public port, so only the Serve part
// inherits it: any other part reading it would bind serve's port.
func (p Part) Inherits(key string) bool {
	return p.Kind == Serve || key != serve.PortVar
}

// QueuePartName is the name of the part running group.
func QueuePartName(group string) string {
	return QueueName + nameSeparator + group
}

// QueuePartOn is the name of the part running group on conn, one of the
// connections of resolved: QueuePartName(group), or that and
// :<connection> when resolved stands for several connections, as a failover
// connection does.
func QueuePartOn(resolved queue.Resolved, group string, conn queue.Connection) string {
	if !resolved.Expanded() {
		return QueuePartName(group)
	}

	return QueuePartName(group) + nameSeparator + conn.Name()
}

// IsQueuePart says whether the part called name runs a queue group.
func IsQueuePart(name string) bool {
	return strings.HasPrefix(name, QueueName+nameSeparator)
}

func detect(project *laravel.Project, cfg devconfig.Config, queued []Part) ([]Part, error) {
	parts := append([]Part{builtIn(ServeName, Serve)}, queued...)

	choice, found, wsErr := websockets(project, cfg.WS)
	if found || wsErr != nil {
		part := builtIn(WSName, WebSocket)
		part.WS = choice
		parts = append(parts, part)
	}

	errs := []error{wsErr}

	for _, name := range slices.Sorted(maps.Keys(cfg.Processes)) {
		part := processPart(name, cfg.Processes[name])
		if slices.ContainsFunc(reservedNames(), part.selectedBy) {
			errs = append(errs, fmt.Errorf("processes.%s %w", name, errBuiltInName))

			continue
		}

		parts = append(parts, part)
	}

	if _, replaced := cfg.Processes[ViteName]; !replaced {
		vite, found, err := viteProcess(os.DirFS(project.Root()))
		errs = append(errs, err)

		if found || err != nil {
			parts = append(parts, processPart(ViteName, vite))
		}
	}

	return parts, errors.Join(errs...)
}

func reservedNames() []string {
	return []string{ServeName, QueueName, WSName}
}

func queueParts(project *laravel.Project, groups queue.DetectedGroups) ([]Part, error) {
	cfg, _, err := groups.Config()
	if err != nil {
		return []Part{builtIn(QueueName, Queue)}, fmt.Errorf("%s: %w", QueueName, err)
	}

	name := queue.ConnectionName(project, cfg.Connection)
	if name == "" {
		return nil, nil
	}

	resolved, err := queue.Resolve(project, name)
	if err != nil {
		return []Part{builtIn(QueueName, Queue)}, fmt.Errorf("%s: %w", QueueName, err)
	}

	if len(resolved.Workers()) == 0 {
		return nil, nil
	}

	parts := make([]Part, 0, len(cfg.GroupNames())*len(resolved.Workers()))

	for _, group := range cfg.GroupNames() {
		for _, conn := range resolved.Workers() {
			part := builtIn(QueuePartOn(resolved, group, conn), Queue)
			part.Group = group
			parts = append(parts, part)
		}
	}

	return parts, nil
}

func builtIn(name string, kind Kind) Part {
	return Part{Name: name, Kind: kind, Watch: true, Group: "", Process: noProcess(), WS: noWS()}
}

func noProcess() devconfig.Process {
	return devconfig.Process{Run: nil, Watch: false, Cwd: "", Env: nil, Port: 0, PortEnv: "", Lazy: false, URL: ""}
}

func noWS() ws.Choice {
	var none ws.Choice

	return none
}

func processPart(name string, process devconfig.Process) Part {
	return Part{Name: name, Kind: Process, Watch: process.Watch, Group: "", Process: process, WS: noWS()}
}

func websockets(project *laravel.Project, cfg devconfig.WS) (ws.Choice, bool, error) {
	choice, err := ws.Choose(project, cfg)

	switch {
	case errors.Is(err, ws.ErrNotFound):
		return noWS(), false, nil
	case err != nil:
		return noWS(), false, fmt.Errorf("detect the websocket server: %w", err)
	default:
		return choice, true, nil
	}
}

type packageManifest struct {
	Scripts map[string]string `json:"scripts"`
}

func viteProcess(app fs.FS) (devconfig.Process, bool, error) {
	raw, err := fs.ReadFile(app, packageJSON)
	if errors.Is(err, fs.ErrNotExist) {
		return noProcess(), false, nil
	}

	if err != nil {
		return noProcess(), false, fmt.Errorf("read %s: %w", packageJSON, err)
	}

	var manifest packageManifest

	err = json.Unmarshal(raw, &manifest)
	if err != nil {
		return noProcess(), false, fmt.Errorf("parse %s: %w", packageJSON, err)
	}

	if _, ok := manifest.Scripts[devScript]; !ok {
		return noProcess(), false, nil
	}

	return devconfig.Process{
		Run:     devconfig.Command{string(NodePackageManager(app)), runScript, devScript},
		Watch:   false,
		Cwd:     "",
		Env:     nil,
		Port:    0,
		PortEnv: "",
		Lazy:    false,
		URL:     "",
	}, true, nil
}

func selectParts(parts []Part, only, except []string) ([]Part, error) {
	var errs []error

	for _, name := range slices.Concat(only, except) {
		if !slices.ContainsFunc(parts, func(part Part) bool { return part.selectedBy(name) }) {
			errs = append(errs, fmt.Errorf("%w %q; parts: %s", ErrUnknownPart, name, strings.Join(Names(parts), ", ")))
		}
	}

	err := errors.Join(errs...)
	if err != nil {
		return nil, err
	}

	return slices.DeleteFunc(parts, func(part Part) bool { return !part.keptBy(only, except) }), nil
}

func (p Part) keptBy(only, except []string) bool {
	return (len(only) == 0 || p.selectedByAny(only)) && !p.selectedByAny(except)
}

// PartMatches says whether selector names part: exactly, or as a prefix
// followed by the name separator, which selects every part of a group such
// as a queue group and its connections.
func PartMatches(part, selector string) bool {
	return part == selector || strings.HasPrefix(part, selector+nameSeparator)
}

func (p Part) selectedBy(name string) bool {
	return PartMatches(p.Name, name)
}

func (p Part) selectedByAny(names []string) bool {
	return slices.ContainsFunc(names, p.selectedBy)
}

// Names are the names of parts, in order.
func Names(parts []Part) []string {
	out := make([]string, len(parts))
	for i, part := range parts {
		out[i] = part.Name
	}

	return out
}
