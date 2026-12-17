// Package devconfig reads laraveld.yaml, the optional per-project file that
// describes what detection cannot know: queue groups, extra processes and
// non-standard server commands. The file is validated against a JSON schema
// generated from the types in this package.
package devconfig

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/watch"
)

// Server names how serve runs the app.
type Server string

// The values serve.server accepts.
const (
	ServerAuto       Server = "auto"
	ServerOctane     Server = "octane"
	ServerArtisan    Server = "artisan"
	ServerFrankenPHP Server = "frankenphp"
	ServerCommand    Server = "command"
)

// OnChange names how serve reacts to a code change.
type OnChange string

// The values serve.on_change accepts.
const (
	OnChangeAuto    OnChange = "auto"
	OnChangeRestart OnChange = "restart"
	OnChangeReload  OnChange = "reload"
	OnChangeNone    OnChange = "none"
)

// Servers is every value serve.server accepts, in the order help lists them.
func Servers() []Server {
	return []Server{ServerAuto, ServerOctane, ServerArtisan, ServerFrankenPHP, ServerCommand}
}

// OnChanges is every value serve.on_change accepts, in the order help lists
// them.
func OnChanges() []OnChange {
	return []OnChange{OnChangeAuto, OnChangeRestart, OnChangeReload, OnChangeNone}
}

const (
	defaultServeWorkers = 2
	defaultIdle         = 10 * time.Minute
)

// MaxPort is the highest TCP port.
const MaxPort = 65535

// JSON pointers, relative to their section, of the settings a command line
// can set too: Error.Pointer names them when such a setting is invalid.
const (
	PointerWorkers       = "/workers"
	PointerServer        = "/server"
	PointerQueues        = "/queues"
	PointerMin           = "/min"
	PointerMax           = "/max"
	PointerJobsPerWorker = "/jobs_per_worker"
)

const (
	serveKey         = "serve"
	runPointer       = "/run"
	idlePointer      = "/idle"
	processesPointer = "/processes"
	portPointer      = "/port"
)

var (
	errLazyWithoutPort        = errors.New("lazy needs a port")
	errURLWithoutPort         = errors.New("url needs a port")
	errPlaceholderWithoutPort = errors.New(placeholderHost + " and " + placeholderPort + " need a port")
	errRunWithServer          = errors.New("serve.run applies only to serve.server " + string(ServerAuto) + ", " +
		string(ServerOctane) + " or " + string(ServerCommand))
)

// Config is laraveld.yaml with every default applied.
//
//nolint:lll // struct tags cannot be wrapped
type Config struct {
	PHP       Command            `json:"php"                jsonschema:"The PHP command artisan runs under. LARAVELD_PHP overrides it."`
	Watch     Watch              `json:"watch"              jsonschema:"Which paths count as a change, relative to the app root."`
	Serve     Serve              `json:"serve"              jsonschema:"The app's web server."`
	Queue     Queue              `json:"queue"              jsonschema:"Queue workers, autoscaled per group."`
	WS        WS                 `json:"ws"                 jsonschema:"The websocket server."`
	Processes map[string]Process `json:"processes,omitzero" jsonschema:"Extra long-running commands of the stack, by name."`
	Idle      Duration           `json:"idle"               jsonschema:"How long a lazy part runs without an open connection before it is stopped."`
	Open      string             `json:"open,omitzero"      jsonschema:"The part whose URL up opens in the browser once it is up, as up --open-part does; up --no-open does not."`
}

// Watch selects the paths whose changes restart or reload processes.
type Watch struct {
	Include []string `json:"include" jsonschema:"Paths to watch; directories are watched recursively."`
	Exclude []string `json:"exclude" jsonschema:"Path prefixes, and *suffix patterns such as *.log, to ignore."`
}

// Serve configures the app's web server.
//
//nolint:lll // struct tags cannot be wrapped
type Serve struct {
	Server   Server   `json:"server"          jsonschema:"auto detects octane, frankenphp or artisan, or runs serve.run when set; octane starts Octane with serve.run when set; command runs serve.run."`
	Workers  int      `json:"workers"         jsonschema:"Workers of an Octane server (octane:start --workers); the other servers and serve.run ignore it."                                                                                                                                                                            minimum:"1"`
	OnChange OnChange `json:"on_change"       jsonschema:"Reaction to a code change; auto follows the server."`
	Run      Command  `json:"run,omitzero"    jsonschema:"A custom server command; {host} and {port} are replaced and the port is in $PORT. With server octane, Octane's start command, such as php artisan octane:start with extra flags; its workers are then in it, not in workers. Not allowed with server artisan or frankenphp."`
	Reload   Command  `json:"reload,omitzero" jsonschema:"A command run on change instead of managing a server process."`
	Lazy     bool     `json:"lazy"            jsonschema:"Start the server on its first connection, stop it after idle."`
}

// WS configures the websocket server.
type WS struct {
	Run  Command `json:"run,omitzero" jsonschema:"A custom websocket server command; {host} and {port} are replaced."`
	Lazy bool    `json:"lazy"         jsonschema:"Start the server on its first connection, stop it after idle."`
}

// Process is an extra long-running command of the stack.
//
//nolint:lll // struct tags cannot be wrapped
type Process struct {
	Run     Command           `json:"run"               jsonschema:"The command to run; {host} and {port} are replaced."`
	Watch   bool              `json:"watch,omitzero"    jsonschema:"Restart the process on change."`
	Cwd     string            `json:"cwd,omitzero"      jsonschema:"Working directory, relative to the app root."`
	Env     map[string]string `json:"env,omitzero"      jsonschema:"Extra environment variables; {host} and {port} are replaced in their values."`
	Port    Port              `json:"port,omitzero"     jsonschema:"The port the process listens on, also in $PORT; port or port_env is required with lazy."`
	PortEnv string            `json:"port_env,omitzero" jsonschema:"An .env key whose value is the port, with port as its default."`
	Lazy    bool              `json:"lazy,omitzero"     jsonschema:"Start the process on its first connection, stop it after idle."`
	URL     string            `json:"url,omitzero"      jsonschema:"The URL status shows and up --open opens; {host} and {port} are the public ones."`
}

// Port is a TCP port, 1 to MaxPort; 0 is no port.
type Port int

// Expanded is p's command and environment with every {host} and {port}
// replaced; the environment is sorted by key.
func (p Process) Expanded(host string, port int) (Command, []string) {
	replacer := placeholders(host, port)

	env := make([]string, 0, len(p.Env))
	for _, key := range slices.Sorted(maps.Keys(p.Env)) {
		env = append(env, key+"="+replacer.Replace(p.Env[key]))
	}

	return p.Run.Expand(host, port), env
}

// ExpandedURL is the process's url with {host} and {port} replaced, empty
// when it sets none.
func (p Process) ExpandedURL(host string, port int) string {
	return placeholders(host, port).Replace(p.URL)
}

// Defaults is the configuration of a project without laraveld.yaml.
func Defaults() Config {
	return Config{
		PHP: Command{laravel.DefaultPHPBin},
		Watch: Watch{
			Include: slices.Clone(watch.LaravelDefaults.Include),
			Exclude: slices.Clone(watch.LaravelDefaults.Exclude),
		},
		Serve: Serve{
			Server:   ServerAuto,
			Workers:  defaultServeWorkers,
			OnChange: OnChangeAuto,
			Run:      nil,
			Reload:   nil,
			Lazy:     false,
		},
		Queue:     Queue{Connection: "", Worker: nil, Wake: true, Groups: nil},
		WS:        WS{Run: nil, Lazy: false},
		Processes: nil,
		Idle:      Duration(defaultIdle),
		Open:      "",
	}
}

// check reports what the schema cannot express: an idle of 0s, a serve.run
// the server does not run, and a process without a port that is lazy or has
// a placeholder, with the pointer src locates.
func (c Config) check(src source) error {
	if c.Idle <= 0 {
		return src.fail(idlePointer, fmt.Errorf("%s: %w", c.Idle, errNotPositive))
	}

	err := c.Serve.checkRun()
	if err != nil {
		return src.fail("/"+serveKey+runPointer, err)
	}

	for _, name := range slices.Sorted(maps.Keys(c.Processes)) {
		err := c.Processes[name].checkPort()
		if err != nil {
			return src.fail(pointerChild(processesPointer, name)+portPointer, err)
		}
	}

	return nil
}

// Listens says whether the process has a port: a fixed one, or one an .env
// key names.
func (p Process) Listens() bool { return p.Port != 0 || p.PortEnv != "" }

func (p Process) checkPort() error {
	switch {
	case p.Listens():
		return nil
	case p.Lazy:
		return errLazyWithoutPort
	case p.URL != "":
		return errURLWithoutPort
	case slices.ContainsFunc(slices.Concat(p.Run, slices.Collect(maps.Values(p.Env))), hasPlaceholder):
		return errPlaceholderWithoutPort
	}

	return nil
}

// Validate reports the first setting of s that laraveld.yaml does not allow,
// with its JSON pointer relative to serve: a serve.run with a server that
// does not run it is reported at PointerServer, since laraveld.yaml itself
// refuses it at serve.run and only a server set elsewhere can cause it.
func (s Serve) Validate() error {
	schema, err := compiled()
	if err != nil {
		return err
	}

	doc, err := jsonValue(s)
	if err != nil {
		return err
	}

	src := source{file: "", positions: nil}

	err = newValidation(schema, src).check(schema.root.Properties[serveKey], doc, "")
	if err != nil {
		return err
	}

	err = s.checkRun()
	if err != nil {
		return src.fail(PointerServer, err)
	}

	return nil
}

// checkRun refuses a serve.run with a server that runs a command of its own.
func (s Serve) checkRun() error {
	if s.Run != nil && (s.Server == ServerArtisan || s.Server == ServerFrankenPHP) {
		return fmt.Errorf("%w, not %s", errRunWithServer, s.Server)
	}

	return nil
}
