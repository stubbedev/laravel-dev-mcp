// Package devconfig reads laraveld.yaml, the optional per-project file that
// describes what detection cannot know: queue groups, extra processes and
// non-standard server commands. The file is validated against a JSON schema
// generated from the types in this package.
package devconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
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

const defaultServeWorkers = 2

// JSON pointers, relative to their section, of the settings a command line
// can set too: Error.Pointer names them when such a setting is invalid.
const (
	PointerWorkers       = "/workers"
	PointerQueues        = "/queues"
	PointerMin           = "/min"
	PointerMax           = "/max"
	PointerJobsPerWorker = "/jobs_per_worker"
)

const (
	serveKey    = "serve"
	minuteUnit  = "m"
	hourUnit    = "h"
	zeroSeconds = "0s"
	zeroMinutes = "0m"
)

var errNegativeDuration = errors.New("negative duration")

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
	Server   Server   `json:"server"          jsonschema:"auto detects octane, frankenphp or artisan; command runs serve.run."`
	Workers  int      `json:"workers"         jsonschema:"Workers of an Octane server (octane:start --workers); the other servers ignore it." minimum:"1"`
	OnChange OnChange `json:"on_change"       jsonschema:"Reaction to a code change; auto follows the server."`
	Run      Command  `json:"run,omitzero"    jsonschema:"A custom server command; {host} and {port} are replaced."`
	Reload   Command  `json:"reload,omitzero" jsonschema:"A command run on change instead of managing a server process."`
}

// WS configures the websocket server.
type WS struct {
	Run Command `json:"run,omitzero" jsonschema:"A custom websocket server command; {host} and {port} are replaced."`
}

// Process is an extra long-running command of the stack.
type Process struct {
	Run   Command           `json:"run"            jsonschema:"The command to run."`
	Watch bool              `json:"watch,omitzero" jsonschema:"Restart the process on change."`
	Cwd   string            `json:"cwd,omitzero"   jsonschema:"Working directory, relative to the app root."`
	Env   map[string]string `json:"env,omitzero"   jsonschema:"Extra environment variables."`
}

// Duration is a time.Duration written in laraveld.yaml as a Go duration
// string such as "5s" or "1m30s".
type Duration time.Duration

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
		},
		Queue:     Queue{Connection: "", Worker: nil, Wake: true, Groups: nil},
		WS:        WS{Run: nil},
		Processes: nil,
	}
}

// Validate reports the first setting of s that laraveld.yaml does not allow,
// with its JSON pointer relative to serve.
func (s Serve) Validate() error {
	schema, err := compiled()
	if err != nil {
		return err
	}

	doc, err := jsonValue(s)
	if err != nil {
		return err
	}

	return newValidation(schema, source{file: "", positions: nil}).check(schema.root.Properties[serveKey], doc, "")
}

// String is d as a Go duration string without trailing zero units: "1m"
// rather than "1m0s", "1h" rather than "1h0m0s".
func (d Duration) String() string {
	return trimZero(trimZero(time.Duration(d).String(), minuteUnit, zeroSeconds), hourUnit, zeroMinutes)
}

func trimZero(text, unit, zero string) string {
	if strings.HasSuffix(text, unit+zero) {
		return strings.TrimSuffix(text, zero)
	}

	return text
}

// MarshalJSON writes the duration as its String form.
func (d Duration) MarshalJSON() ([]byte, error) {
	out, err := json.Marshal(d.String())
	if err != nil {
		return nil, fmt.Errorf("duration %d: %w", int64(d), err)
	}

	return out, nil
}

// UnmarshalJSON reads a Go duration string.
func (d *Duration) UnmarshalJSON(raw []byte) error {
	var text string

	err := json.Unmarshal(raw, &text)
	if err != nil {
		return fmt.Errorf("duration: %w", err)
	}

	parsed, err := parseDuration(text)
	if err != nil {
		return err
	}

	*d = parsed

	return nil
}

func parseDuration(text string) (Duration, error) {
	parsed, err := time.ParseDuration(text)
	if err != nil {
		return 0, fmt.Errorf("duration: %w", err)
	}

	if parsed < 0 {
		return 0, fmt.Errorf("duration %q: %w", text, errNegativeDuration)
	}

	return Duration(parsed), nil
}
