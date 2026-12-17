// Package serve runs a Laravel app's web server: it picks the server the app
// uses, builds its command, and decides what each kind of file change asks of
// it.
package serve

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/watch"
)

// Reaction is what a change asks of a running server. Its values are the
// reactions serve.on_change names.
type Reaction string

const (
	// Nothing leaves the server as it is: it picks the change up by itself.
	Nothing = Reaction(devconfig.OnChangeNone)
	// Reload reloads the server's workers in place.
	Reload = Reaction(devconfig.OnChangeReload)
	// Restart stops the server's process group and starts it again.
	Restart = Reaction(devconfig.OnChangeRestart)
)

// octaneServer is the server Laravel Octane runs the app on.
type octaneServer string

// The servers Octane supports.
const (
	swoole     octaneServer = "swoole"
	roadRunner octaneServer = "roadrunner"
	frankenPHP octaneServer = "frankenphp"
)

// DefaultPort is the port of every server when nothing sets one.
const DefaultPort = 8000

// DefaultHost is the loopback address every server laraveld starts, and its
// own MCP endpoint, listens on when nothing sets a host.
const DefaultHost = "127.0.0.1"

// HTTPScheme is the scheme of the URL of an HTTP listener.
const HTTPScheme = "http://"

const (
	octaneConfigName = "octane"
	octaneServerKey  = octaneConfigName + ".server"
	octaneServerEnv  = "OCTANE_SERVER"
	octanePortKey    = octaneConfigName + ".port"
	octanePortEnv    = "OCTANE_PORT"
	octaneHostKey    = octaneConfigName + ".host"
	octaneHostEnv    = "OCTANE_HOST"
	octaneDefault    = roadRunner
	serverPortEnv    = "SERVER_PORT"
	frankenPHPBin    = "frankenphp"
	caddyfile        = "Caddyfile"
	publicDir        = "public"
	inPhrase         = " in "
	overPhrase       = " over "
	octaneStart      = "octane:start"
	artisanServe     = "serve"
	runKey           = "serve.run"
	reloadKey        = "serve.reload"
)

// InComposerLock is the reason naming pkg as found in composer.lock.
func InComposerLock(pkg string) string { return pkg + inPhrase + laravel.ComposerLockFile }

// InConfig is the reason naming key as set in laraveld.yaml.
func InConfig(key string) string { return key + inPhrase + devconfig.FileName }

// PortVar is the environment variable that sets the port of any server, and
// that a custom server command gets its port in.
const PortVar = "PORT"

var (
	// errOctaneMissing is serve.server octane in an app without laravel/octane.
	errOctaneMissing = errors.New(laravel.OctanePackage + " is not" + inPhrase + laravel.ComposerLockFile)
	// errUnknownOctaneServer is an octane.server that Octane does not support.
	errUnknownOctaneServer = errors.New("unknown Octane server")
	// errNoCommand is serve.server command without serve.run or serve.reload.
	errNoCommand = errors.New("serve.server is command but neither " + runKey + " nor " +
		reloadKey + " is set")
	// errUnknownServer is a serve.server value with no profile.
	errUnknownServer = errors.New("unknown server")
	// errNoReload is serve.on_change reload for a server that cannot reload.
	errNoReload = errors.New("the server has no reload")
	// errNoProcess is serve.on_change restart when serve manages no process.
	errNoProcess = errors.New("serve runs no server process to restart")
	// errUnknownOnChange is a serve.on_change value with no reaction.
	errUnknownOnChange = errors.New("unknown on_change")
)

// Listen is where a server listens.
type Listen struct {
	Host string
	Port int
}

// Address is host:port as servers take it, with IPv6 hosts bracketed.
func (l Listen) Address() string {
	return net.JoinHostPort(l.Host, strconv.Itoa(l.Port))
}

// Flags are the --host and --port options artisan's servers take.
func (l Listen) Flags() []string {
	return []string{"--host=" + l.Host, "--port=" + strconv.Itoa(l.Port)}
}

// Options is how the server is asked to run.
type Options struct {
	Listen

	PHP     devconfig.Command
	Workers int
}

// Profile is one way of serving an app: the command, where its port comes
// from, and what each kind of change asks of it.
type Profile struct {
	ListenKeys

	// Name is how status lines name the server.
	Name string
	// Argv is the server command; nil when the server runs outside serve,
	// which then only runs Reload on change.
	Argv func(o Options) []string
	// Env is the environment the server gets on top of serve's own.
	Env func(o Options) []string
	// Workers reports whether Options.Workers applies.
	Workers bool
	// OnChange is the reaction to a batch of changes of the given kind.
	OnChange func(kind watch.Kind) Reaction
	// Reload is the command that reloads the running server; nil when the
	// server has no reload.
	Reload func(o Options) []string
	// FrankenPHPManager reports whether Argv is Octane's FrankenPHP manager,
	// which serve replaces with the frankenphp run it starts, as
	// OctaneFrankenPHP does.
	FrankenPHPManager bool
}

// ListenKeys are where a server's port and host come from: the keys looked
// up for each in the environment Lookup gives, in order.
type ListenKeys struct {
	// PortEnv are the keys consulted for the port, in order.
	PortEnv []string
	// HostEnv are the keys consulted for the host, in order.
	HostEnv []string

	config map[string]string
}

// WithConfig is k with the app's config keys among its keys resolved to
// their static config values, read without booting PHP.
func (k ListenKeys) WithConfig(project *laravel.Project, keys ...string) (ListenKeys, error) {
	k.config = make(map[string]string, len(keys))

	for _, key := range keys {
		value, err := staticConfig(project, key)
		if err != nil {
			return ListenKeys{}, err
		}

		k.config[key] = laravel.PHPString(value.Value)
	}

	return k, nil
}

// Lookup is env with the config keys WithConfig resolved replaced by their
// static config values, empty when unset.
func (k ListenKeys) Lookup(env func(string) string) func(string) string {
	return func(key string) string {
		if value, ok := k.config[key]; ok {
			return value
		}

		return env(key)
	}
}

// Host is the first non-empty value of the HostEnv keys in the environment
// Lookup gives, empty when none is set.
func (k ListenKeys) Host(env func(string) string) string {
	return firstSet(k.Lookup(env), k.HostEnv)
}

// octaneProfile serves the app with `php artisan octane:start` on server. Swoole
// and RoadRunner reload their workers on a code change with
// `php artisan octane:reload`; FrankenPHP restarts and has no reload, since
// serve runs the frankenphp run Octane starts in place of Octane's manager,
// whose octane:stop removes the state file octane:reload needs. octane:start
// --server --host --port --workers and octane:reload --server exist since
// laravel/octane 1.0, and octane:reload exits 1 when no server runs; Octane
// takes its port from config('octane.port'), else OCTANE_PORT, since 1.3.6,
// its host from config('octane.host'), else OCTANE_HOST, since 1.3.7, and
// runs FrankenPHP since 2.2.0. The config Octane merges from its package sets
// neither key.
func octaneProfile(server octaneServer) Profile {
	serverFlag := "--server=" + string(server)
	codeReaction := Reload
	reload := func(o Options) []string { return laravel.ArtisanCommand(o.PHP, "octane:reload", serverFlag) }

	if server == frankenPHP {
		codeReaction, reload = Restart, nil
	}

	return Profile{
		Name: "octane (" + string(server) + ")",
		Argv: func(o Options) []string {
			return laravel.ArtisanCommand(o.PHP, slices.Concat([]string{octaneStart, serverFlag}, o.Flags(),
				[]string{"--workers=" + strconv.Itoa(o.Workers)})...)
		},
		Env:      noEnv,
		PortEnv:  []string{octanePortKey, octanePortEnv},
		HostEnv:  []string{octaneHostKey, octaneHostEnv},
		config:   nil,
		Workers:  true,
		OnChange: codeOr(codeReaction, Restart),
		Reload:   reload,

		FrankenPHPManager: server == frankenPHP,
	}
}

// frankenPHPProfile serves the app with `frankenphp php-server` in classic
// mode, where every request boots the app: a code change needs nothing, an
// env or dependency change a restart. Needs FrankenPHP 1.0 or later.
func frankenPHPProfile() Profile {
	return Profile{
		Name: frankenPHPBin,
		Argv: func(o Options) []string {
			return []string{frankenPHPBin, "php-server", "--listen", o.Address(), "--root", publicDir}
		},
		Env:      noEnv,
		PortEnv:  []string{serverPortEnv},
		HostEnv:  nil,
		config:   nil,
		Workers:  false,
		OnChange: codeOr(Nothing, Restart),
		Reload:   nil,

		FrankenPHPManager: false,
	}
}

// artisanProfile serves the app with `php artisan serve`, which boots the app on
// every request and restarts itself when .env changes, since Laravel 8.0.
func artisanProfile() Profile {
	return Profile{
		Name: string(devconfig.ServerArtisan),
		Argv: func(o Options) []string {
			return laravel.ArtisanCommand(o.PHP, slices.Concat([]string{artisanServe}, o.Flags())...)
		},
		Env:      noEnv,
		PortEnv:  []string{serverPortEnv},
		HostEnv:  nil,
		config:   nil,
		Workers:  false,
		OnChange: codeOr(Nothing, Nothing),
		Reload:   nil,

		FrankenPHPManager: false,
	}
}

// commandProfile serves the app with run, a custom server command whose {host} and
// {port} are replaced and which gets its port in PortVar. Every change
// restarts it; reload, when set, is what serve.on_change reload runs instead
// for code changes.
func commandProfile(run, reload devconfig.Command) Profile {
	return Profile{
		Name:     string(devconfig.ServerCommand),
		Argv:     nil,
		Env:      noEnv,
		PortEnv:  nil,
		HostEnv:  nil,
		config:   nil,
		Workers:  false,
		OnChange: codeOr(Restart, Restart),
		Reload:   fixedReload(reload),

		FrankenPHPManager: false,
	}.startedWith(run)
}

// CommandEnv is the environment a custom server command listening on port
// gets on top of the caller's.
func CommandEnv(port int) []string { return []string{PortVar + "=" + strconv.Itoa(port)} }

// externalReloadProfile is a server serve does not run, such as php-fpm behind nginx:
// serve only runs reload on every change.
func externalReloadProfile(reload devconfig.Command) Profile {
	return Profile{
		Name:     string(devconfig.ServerCommand),
		Argv:     nil,
		Env:      noEnv,
		PortEnv:  nil,
		HostEnv:  nil,
		config:   nil,
		Workers:  false,
		OnChange: codeOr(Reload, Reload),
		Reload:   fixedReload(reload),

		FrankenPHPManager: false,
	}
}

// Managed reports whether serve runs the server process itself.
func (p Profile) Managed() bool { return p.Argv != nil }

func firstSet(lookup func(string) string, keys []string) string {
	for _, key := range keys {
		if value := lookup(key); value != "" {
			return value
		}
	}

	return ""
}

// WithOnChange returns p reacting to code changes as onChange says; env and
// dependency changes keep the profile's reaction. Auto keeps p as it is.
func (p Profile) WithOnChange(onChange devconfig.OnChange) (Profile, error) {
	var code Reaction

	switch onChange {
	case devconfig.OnChangeAuto:
		return p, nil
	case devconfig.OnChangeNone:
		code = Nothing
	case devconfig.OnChangeRestart:
		if !p.Managed() {
			return Profile{}, fmt.Errorf("on_change %s: %w", onChange, errNoProcess)
		}

		code = Restart
	case devconfig.OnChangeReload:
		if p.Reload == nil {
			return Profile{}, fmt.Errorf("on_change %s with %s: %w", onChange, p.Name, errNoReload)
		}

		code = Reload
	default:
		return Profile{}, fmt.Errorf("%w %q", errUnknownOnChange, onChange)
	}

	profileReaction := p.OnChange
	p.OnChange = func(kind watch.Kind) Reaction {
		if kind == watch.Code {
			return code
		}

		return profileReaction(kind)
	}

	return p, nil
}

// startedWith is p started with run instead of its own command: a custom
// server command whose {host} and {port} are replaced and which gets its port
// in PortVar. Options.Workers does not apply, since run says the workers.
func (p Profile) startedWith(run devconfig.Command) Profile {
	p.Argv = func(o Options) []string { return run.Expand(o.Host, o.Port) }
	p.Env = func(o Options) []string { return CommandEnv(o.Port) }
	p.Workers = false

	return p
}

// Detect picks the profile for the app from cfg.Server, and for auto from
// serve.run and serve.reload, composer.lock, config('octane.server') read
// statically, a Caddyfile in the app root and a frankenphp binary found by
// lookPath; it never boots PHP. Octane with serve.run is the Octane profile
// started with serve.run. reason says what decided it, empty when cfg.Server
// named the server and nothing else was read.
func Detect(
	project *laravel.Project, cfg devconfig.Serve, lookPath func(string) (string, error),
) (Profile, string, error) {
	switch cfg.Server {
	case devconfig.ServerAuto:
		return detectAuto(project, cfg, lookPath)
	case devconfig.ServerOctane:
		if !project.HasPackage(laravel.OctanePackage) {
			return Profile{}, "", errOctaneMissing
		}

		return detectExplicitOctane(project, cfg.Run)
	case devconfig.ServerFrankenPHP:
		return frankenPHPProfile(), "", nil
	case devconfig.ServerArtisan:
		return artisanProfile(), "", nil
	case devconfig.ServerCommand:
		profile, reason, ok := configured(cfg)
		if !ok {
			return Profile{}, "", errNoCommand
		}

		return profile, reason, nil
	default:
		return Profile{}, "", fmt.Errorf("%w %q", errUnknownServer, cfg.Server)
	}
}

func detectAuto(
	project *laravel.Project, cfg devconfig.Serve, lookPath func(string) (string, error),
) (Profile, string, error) {
	if profile, reason, ok := configured(cfg); ok {
		return profile, reason, nil
	}

	if project.HasPackage(laravel.OctanePackage) {
		profile, reason, err := detectOctane(project)
		if err != nil {
			return Profile{}, "", err
		}

		return profile, InComposerLock(laravel.OctanePackage) + ", " + reason, nil
	}

	noOctane := "no " + InComposerLock(laravel.OctanePackage)

	_, err := os.Stat(project.Path(caddyfile))
	if err == nil {
		return frankenPHPProfile(), caddyfile + " in the app root, " + noOctane, nil
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return Profile{}, "", fmt.Errorf("detect the server: %w", err)
	}

	path, err := lookPath(frankenPHPBin)
	if err == nil {
		return frankenPHPProfile(), frankenPHPBin + " at " + path + ", " + noOctane, nil
	}

	return artisanProfile(), noOctane + ", no " + caddyfile + " or " + frankenPHPBin + " binary", nil
}

func configured(cfg devconfig.Serve) (Profile, string, bool) {
	switch {
	case cfg.Run != nil:
		return commandProfile(cfg.Run, cfg.Reload), InConfig(runKey), true
	case cfg.Reload != nil:
		return externalReloadProfile(cfg.Reload), InConfig(reloadKey) + " without " + runKey, true
	default:
		var none Profile

		return none, "", false
	}
}

// detectExplicitOctane is the Octane profile of serve.server octane, started
// with run instead of octane:start when run is set.
func detectExplicitOctane(project *laravel.Project, run devconfig.Command) (Profile, string, error) {
	profile, reason, err := detectOctane(project)
	if err != nil || run == nil {
		return profile, reason, err
	}

	return profile.startedWith(run), reason + ", " + InConfig(runKey), nil
}

func detectOctane(project *laravel.Project) (Profile, string, error) {
	server, reason, err := readOctaneServer(project)
	if err != nil {
		return Profile{}, "", err
	}

	profile := octaneProfile(server)

	profile.ListenKeys, err = profile.WithConfig(project, octanePortKey, octaneHostKey)
	if err != nil {
		return Profile{}, "", err
	}

	return profile, reason, nil
}

func staticConfig(project *laravel.Project, key string) (laravel.ConfigValue, error) {
	value, err := project.Config(key)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return value, fmt.Errorf("read config('%s'): %w", key, err)
	}

	return value, nil
}

func readOctaneServer(project *laravel.Project) (octaneServer, string, error) {
	value, err := staticConfig(project, octaneServerKey)
	if err != nil {
		return "", "", err
	}

	envValue, envSet := project.LookupEnv(octaneServerEnv)
	name, fromConfig := value.Value.(string)

	var reason string

	switch {
	case fromConfig && (!envSet || name != envValue):
		sources, err := project.ConfigSources(octaneConfigName)
		if err != nil {
			return "", "", fmt.Errorf("find the %s config files: %w", octaneConfigName, err)
		}

		reason = octaneServerKey + "=" + name + inPhrase + strings.Join(sources, overPhrase)
	case fromConfig || envSet:
		name, reason = envValue, octaneServerEnv+"="+envValue
	default:
		name, reason = string(octaneDefault), "Octane's default server "+string(octaneDefault)
	}

	server := octaneServer(name)
	if !slices.Contains([]octaneServer{swoole, roadRunner, frankenPHP}, server) {
		return "", "", fmt.Errorf("%s: %w %q", reason, errUnknownOctaneServer, name)
	}

	return server, reason, nil
}

func codeOr(code, other Reaction) func(watch.Kind) Reaction {
	return func(kind watch.Kind) Reaction {
		if kind == watch.Code {
			return code
		}

		return other
	}
}

func fixedReload(reload devconfig.Command) func(Options) []string {
	if reload == nil {
		return nil
	}

	return func(Options) []string { return reload }
}

func noEnv(Options) []string { return nil }
