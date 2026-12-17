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

	errDuplicatePart = errors.New("names a built-in part")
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
}

// Plan decides what runs for the app: serve always; one queue:<group> part
// per queue group unless the queue connection is sync or unset; ws when the
// app has a websocket server; each of cfg.Processes; and vite, the
// package.json dev script run with the package manager of the lockfile, unless
// processes.vite replaces it. only keeps the parts it names, except drops
// them; a name also selects the parts named <name>:<anything>, so queue
// selects every group. A name that selects nothing wraps ErrUnknownPart.
// When groups holds an error, Plan fails with it if the plan would run the
// queue or only or except names a queue group.
func Plan(
	project *laravel.Project,
	cfg devconfig.Config,
	groups queue.DetectedGroups,
	only, except []string,
) ([]Part, error) {
	queued, queueErr := queueParts(project, groups)
	if queueErr != nil && slices.ContainsFunc(slices.Concat(only, except), IsQueuePart) {
		return nil, queueErr
	}

	parts, err := detect(project, cfg, queued)
	if err != nil {
		return nil, err
	}

	selected, err := selectParts(parts, only, except)
	if err != nil {
		return nil, err
	}

	if queueErr != nil && slices.ContainsFunc(selected, func(part Part) bool { return part.Kind == Queue }) {
		return nil, queueErr
	}

	return selected, nil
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

// IsQueuePart says whether the part called name runs a queue group.
func IsQueuePart(name string) bool {
	return strings.HasPrefix(name, QueueName+nameSeparator)
}

func detect(project *laravel.Project, cfg devconfig.Config, queued []Part) ([]Part, error) {
	parts := append([]Part{builtIn(ServeName, Serve)}, queued...)

	hasWS, err := websockets(project, cfg.WS)
	if err != nil {
		return nil, err
	}

	if hasWS {
		parts = append(parts, builtIn(WSName, WebSocket))
	}

	builtIns := len(parts)

	for _, name := range slices.Sorted(maps.Keys(cfg.Processes)) {
		if slices.ContainsFunc(parts[:builtIns], func(part Part) bool { return part.Name == name }) {
			return nil, fmt.Errorf("processes.%s %w", name, errDuplicatePart)
		}

		parts = append(parts, processPart(name, cfg.Processes[name]))
	}

	if _, replaced := cfg.Processes[ViteName]; replaced {
		return parts, nil
	}

	vite, found, err := viteProcess(os.DirFS(project.Root()))
	if err != nil {
		return nil, err
	}

	if found {
		parts = append(parts, processPart(ViteName, vite))
	}

	return parts, nil
}

func queueParts(project *laravel.Project, groups queue.DetectedGroups) ([]Part, error) {
	cfg, _, err := groups.Config()
	if err != nil {
		return []Part{builtIn(QueueName, Queue)}, fmt.Errorf("%s: %w", QueueName, err)
	}

	if !queue.Queued(project, queue.ConnectionName(project, cfg.Connection)) {
		return nil, nil
	}

	parts := make([]Part, 0, len(cfg.GroupNames()))

	for _, group := range cfg.GroupNames() {
		part := builtIn(QueuePartName(group), Queue)
		part.Group = group
		parts = append(parts, part)
	}

	return parts, nil
}

func builtIn(name string, kind Kind) Part {
	return Part{Name: name, Kind: kind, Watch: true, Group: "", Process: noProcess()}
}

func noProcess() devconfig.Process {
	return devconfig.Process{Run: nil, Watch: false, Cwd: "", Env: nil}
}

func processPart(name string, process devconfig.Process) Part {
	return Part{Name: name, Kind: Process, Watch: process.Watch, Group: "", Process: process}
}

func websockets(project *laravel.Project, cfg devconfig.WS) (bool, error) {
	_, _, err := ws.Detect(project, cfg, ws.Options{Host: "", Port: 0, PHP: nil, Debug: false})

	switch {
	case errors.Is(err, ws.ErrNotFound):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("detect the websocket server: %w", err)
	default:
		return true, nil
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
		Run:   devconfig.Command{string(NodePackageManager(app)), runScript, devScript},
		Watch: false,
		Cwd:   "",
		Env:   nil,
	}, true, nil
}

func selectParts(parts []Part, only, except []string) ([]Part, error) {
	for _, name := range slices.Concat(only, except) {
		if !slices.ContainsFunc(parts, func(part Part) bool { return part.selectedBy(name) }) {
			return nil, fmt.Errorf("%w %q; parts: %s", ErrUnknownPart, name, strings.Join(Names(parts), ", "))
		}
	}

	return slices.DeleteFunc(parts, func(part Part) bool {
		return (len(only) > 0 && !part.selectedByAny(only)) || part.selectedByAny(except)
	}), nil
}

func (p Part) selectedBy(name string) bool {
	return p.Name == name || strings.HasPrefix(p.Name, name+nameSeparator)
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
