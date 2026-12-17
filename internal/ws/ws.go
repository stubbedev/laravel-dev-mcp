// Package ws runs a Laravel app's websocket server: it picks the server the
// app uses and builds its command.
package ws

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/serve"
)

const (
	// HostEnv is the .env key of the host Reverb listens on.
	HostEnv = "REVERB_SERVER_HOST"
	// PortEnv is the .env key of the port Reverb listens on; REVERB_PORT is
	// what clients are told to connect to.
	PortEnv = "REVERB_SERVER_PORT"
	// DefaultPort is the port when nothing sets one.
	DefaultPort = 8080
	// HostKey is the config key of the host reverb:start listens on.
	HostKey = reverbServerKey + ".host"
	// PortKey is the config key of the port reverb:start listens on.
	PortKey = reverbServerKey + ".port"

	reverb           = "reverb"
	reverbConfigName = reverb
	reverbServerKey  = reverbConfigName + ".servers." + reverb
	runKey           = "ws.run"
	debugFlag        = "--debug"
	reverbStart      = "reverb:start"
)

var (
	// ErrNotFound is an app with neither Laravel Reverb nor ws.run.
	ErrNotFound = errors.New("no websocket server found: install " + laravel.ReverbPackage + " or set " + runKey)
	// ErrNoDebug is Options.Debug for a server other than Reverb.
	ErrNoDebug = errors.New("debug output applies only to " + laravel.ReverbPackage + ", not to " + runKey)
)

// Options is how the server is asked to run.
type Options struct {
	serve.Listen

	PHP   devconfig.Command
	Debug bool
}

// Server is the websocket server command of an app.
type Server struct {
	// Name is how status lines name the server.
	Name string
	// Argv is the server command.
	Argv []string
	// Env is the environment the server gets on top of the caller's.
	Env []string
}

// Profile is the websocket server of an app before it knows where it
// listens: its name, where its port and host come from, and how its command
// is built.
type Profile struct {
	serve.ListenKeys

	// Name is how status lines name the server.
	Name string
	// Argv is the server command for the options.
	Argv func(o Options) []string
	// Env is the environment the server gets on top of the caller's.
	Env func(o Options) []string
	// Debug reports whether Options.Debug applies.
	Debug bool
}

// Server is the profile's command for the options; ErrNoDebug when they ask
// for debug output and the profile has none.
func (p Profile) Server(o Options) (Server, error) {
	if o.Debug && !p.Debug {
		return Server{}, ErrNoDebug
	}

	return Server{Name: p.Name, Argv: p.Argv(o), Env: p.Env(o)}, nil
}

// Choose picks the server for the app: ws.run from cfg with {host} and
// {port} replaced and the port in serve.PortVar, else Reverb when
// laravel/reverb is in composer.lock. reason says what decided it.
// reverb:start --host --port --debug exist since laravel/reverb 1.0, and
// without --host and --port it listens on config('reverb.servers.reverb.host')
// and config('reverb.servers.reverb.port'), which default to HostEnv and
// PortEnv. Reverb's port is looked up as that config key, read statically
// from the app's config/reverb.php over the package's, then PortEnv; its
// host as that config key only when the app publishes config/reverb.php,
// since the package's default 0.0.0.0 would listen on every interface, then
// HostEnv. ws.run's port and host are PortEnv and HostEnv.
func Choose(project *laravel.Project, cfg devconfig.WS) (Profile, string, error) {
	if cfg.Run != nil {
		return Profile{
			PortEnv: []string{PortEnv},
			HostEnv: []string{HostEnv},
			Name:    filepath.Base(cfg.Run[0]),
			Argv:    func(o Options) []string { return cfg.Run.Expand(o.Host, o.Port) },
			Env:     func(o Options) []string { return serve.CommandEnv(o.Port) },
			Debug:   false,
		}, serve.InConfig(runKey), nil
	}

	if !project.HasPackage(laravel.ReverbPackage) {
		return Profile{}, "", ErrNotFound
	}

	keys, err := reverbListenKeys(project)
	if err != nil {
		return Profile{}, "", err
	}

	return Profile{
		ListenKeys: keys,
		Name:       reverb,
		Argv: func(o Options) []string {
			argv := laravel.ArtisanCommand(o.PHP, slices.Concat([]string{reverbStart}, o.Flags())...)
			if o.Debug {
				argv = append(argv, debugFlag)
			}

			return argv
		},
		Env:   func(Options) []string { return nil },
		Debug: true,
	}, serve.InComposerLock(laravel.ReverbPackage), nil
}

// Detect is the server Choose picks, listening as options say.
func Detect(project *laravel.Project, cfg devconfig.WS, options Options) (Server, string, error) {
	profile, reason, err := Choose(project, cfg)
	if err != nil {
		return Server{}, "", err
	}

	server, err := profile.Server(options)
	if err != nil {
		return Server{}, "", err
	}

	return server, reason, nil
}

// ConfigFile is the app's config/reverb.php, relative to its root.
func ConfigFile() string { return laravel.ConfigFilePaths(reverbConfigName).App }

func reverbListenKeys(project *laravel.Project) (serve.ListenKeys, error) {
	sources, err := project.ConfigSources(reverbConfigName)
	if err != nil {
		return serve.ListenKeys{}, fmt.Errorf("find the %s config files: %w", reverbConfigName, err)
	}

	keys := serve.ListenKeys{PortEnv: []string{PortKey, PortEnv}, HostEnv: []string{HostEnv}}
	configKeys := []string{PortKey}

	if slices.Contains(sources, ConfigFile()) {
		keys.HostEnv = []string{HostKey, HostEnv}
		configKeys = append(configKeys, HostKey)
	}

	keys, err = keys.WithConfig(project, configKeys...)
	if err != nil {
		return serve.ListenKeys{}, fmt.Errorf("read the %s config: %w", reverbConfigName, err)
	}

	return keys, nil
}
