package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/procgroup"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/watch"
	"github.com/stubbedev/laraveld/version"
)

const (
	serveName    = stack.ServeName
	serverFlag   = "server"
	hostFlag     = "host"
	portFlag     = "port"
	workersFlag  = "workers"
	onChangeFlag = "on-change"
	enumSep      = "|"
)

var (
	errExtraBeforeDash = errors.New("extra server arguments go after --")
	errNotApplicable   = errors.New("does not apply")
	errInvalidValue    = errors.New("invalid value")
	errLazyUnmanaged   = errors.New("serve.lazy needs a server process; serve.reload without serve.run runs none")
)

type serveFlags struct {
	server   devconfig.Server
	host     string
	port     int
	workers  int
	onChange devconfig.OnChange
	noWatch  watchSwitch
}

type serveRequest struct {
	settings devconfig.Serve
	source   string
	host     string
	port     int
	extra    []string
}

type servePlan struct {
	profile serve.Profile
	reason  string
	options serve.Options
	command supervisedCommand
	specAt  func(serve.Options) procgroup.Spec
	listen  func(rundir.Part) listening
}

func newServeCmd(env *Env) *cobra.Command {
	var flags serveFlags

	cmd := new(cobra.Command)
	cmd.Use = serveName + " [flags] [-- extra server args...]"
	cmd.Short = "Run the app's web server and reload or restart it on change"
	cmd.Long = "Run the app's web server as its own process group and react to file changes the way the server " +
		"needs: a worker reload for Octane on Swoole or RoadRunner, a restart for Octane on FrankenPHP and on " +
		".env or composer.lock changes, nothing where every request boots the app.\n\n" +
		"--" + serverFlag + " auto picks serve.run from " + devconfig.FileName + ", Octane when laravel/octane is " +
		"installed, FrankenPHP when the app has a Caddyfile or frankenphp is on PATH, else php artisan serve. " +
		"--" + serverFlag + " octane with serve.run keeps Octane's reload and change reactions but starts it with " +
		"serve.run, where the workers and any other octane:start flags go.\n" +
		"The port is --" + portFlag + ", else $" + serve.PortVar + ", else the server's config or .env key " +
		"(such as octane.port, then OCTANE_PORT), else the server's default. " + devconfig.PHPEnv +
		" overrides the PHP command.\n" +
		"With serve.reload and no serve.run, serve runs no server and only runs serve.reload on change.\n" +
		lazyHelp()
	cmd.Example = "  " + version.Name + " serve\n" +
		"  " + version.Name + " serve --" + portFlag + " 8080 --" + workersFlag + " 4\n" +
		"  " + version.Name + " serve --" + serverFlag + " octane --" + onChangeFlag + " reload\n" +
		"  " + version.Name + " serve -- --log-level=debug"
	cmd.Args = extraServerArgs
	cmd.RunE = func(cmd *cobra.Command, args []string) error { return flags.run(cmd, env, args) }

	flags.register(cmd.Flags())

	return cmd
}

func (f *serveFlags) register(flags *pflag.FlagSet) {
	defaults := devconfig.Defaults().Serve
	f.server = defaults.Server
	f.onChange = defaults.OnChange

	flags.Var(&enumFlag[devconfig.Server]{value: &f.server, allowed: devconfig.Servers()}, serverFlag,
		"the server to run; when unset, serve.server from "+devconfig.FileName)
	flags.StringVar(&f.host, hostFlag, "",
		"the address to listen on; when unset, the server's config or .env key, else "+serve.DefaultHost)
	flags.IntVar(
		&f.port,
		portFlag,
		0,
		"the port to listen on; when unset, $"+serve.PortVar+", the server's config or .env key, else its default",
	)
	flags.IntVar(&f.workers, workersFlag, defaults.Workers,
		"workers of an Octane server; when unset, serve.workers from "+devconfig.FileName)
	flags.Var(&enumFlag[devconfig.OnChange]{value: &f.onChange, allowed: devconfig.OnChanges()}, onChangeFlag,
		"the reaction to a code change; when unset, serve.on_change from "+devconfig.FileName)
	f.noWatch.register(flags, noWatchUsage)
}

func extraServerArgs(cmd *cobra.Command, args []string) error {
	if len(args) > 0 && cmd.ArgsLenAtDash() != 0 {
		return usageError(cmd, errExtraBeforeDash)
	}

	return nil
}

func (f *serveFlags) run(cmd *cobra.Command, env *Env, extra []string) error {
	app, err := env.loadApp()
	if err != nil {
		return err
	}

	plan, err := planServe(env, app, f.request(cmd.Flags(), app.cfg.Serve, extra))
	if err != nil {
		return flagError(cmd, err, map[string]string{
			devconfig.PointerWorkers: workersFlag, devconfig.PointerServer: serverFlag,
		})
	}

	err = checkServeFlags(cmd, plan, extra)
	if err != nil {
		return err
	}

	return runPart(
		cmd.Context(),
		env,
		partRun{root: app.root, command: serveName, watching: f.noWatch.of(app), part: plan.part()},
	)
}

func (f *serveFlags) request(flags *pflag.FlagSet, file devconfig.Serve, extra []string) serveRequest {
	settings := f.settings(flags, file)

	return serveRequest{
		settings: settings,
		source:   serverSource(flags, settings.Server),
		host:     f.host,
		port:     f.port,
		extra:    extra,
	}
}

func checkServeFlags(cmd *cobra.Command, plan servePlan, extra []string) error {
	flags := cmd.Flags()

	if plan.profile.Managed() {
		if flags.Changed(workersFlag) && !plan.profile.Workers {
			return usageError(cmd, fmt.Errorf("--%s %w to %s", workersFlag, errNotApplicable, plan.profile.Name))
		}

		return nil
	}

	for _, name := range [...]string{hostFlag, portFlag, workersFlag, noWatchFlag} {
		if flags.Changed(name) {
			return usageError(cmd, fmt.Errorf("--%s %w without serve.run", name, errNotApplicable))
		}
	}

	if len(extra) > 0 {
		return usageError(cmd, fmt.Errorf("extra server arguments %w without serve.run", errNotApplicable))
	}

	return nil
}

func configuredServe(cfg devconfig.Serve) serveRequest {
	return serveRequest{settings: cfg, source: configSource(cfg.Server), host: "", port: 0, extra: nil}
}

func planServe(env *Env, app loadedApp, req serveRequest) (servePlan, error) {
	err := checkPortFlag(req.port)
	if err != nil {
		return servePlan{}, invalid(err)
	}

	err = req.settings.Validate()
	if err != nil {
		return servePlan{}, fmt.Errorf("check the serve settings: %w", err)
	}

	profile, reason, err := serve.Detect(app.project, req.settings, exec.LookPath)
	if err != nil {
		return servePlan{}, fmt.Errorf("choose the server: %w", err)
	}

	profile, err = profile.WithOnChange(req.settings.OnChange)
	if err != nil {
		return servePlan{}, invalid(err)
	}

	if req.settings.Lazy && !profile.Managed() {
		return servePlan{}, invalid(errLazyUnmanaged)
	}

	port := 0
	if profile.Managed() {
		port, err = resolvePort(req.port, profile.Lookup(app.env),
			slices.Concat([]string{serve.PortVar}, profile.PortEnv), serve.DefaultPort)
		if err != nil {
			return servePlan{}, invalid(err)
		}
	}

	options := serve.Options{
		Host:    cmp.Or(req.host, profile.Host(app.env), serve.DefaultHost),
		Port:    port,
		PHP:     app.php,
		Workers: req.settings.Workers,
	}

	specAt := serveSpec(env, app.root, profile, req.extra)

	return servePlan{
		profile: profile,
		reason:  joinNonEmpty(req.source, reason),
		options: options,
		command: supervisedCommand{
			name:     serveName,
			spec:     specAt(options),
			groups:   env.process.groups,
			clock:    env.process.clock,
			onChange: nil,
			grace:    defaultGrace,
			starter:  managerStarter(env, app.root, profile),
		},
		specAt: specAt,
		listen: func(state rundir.Part) listening { return env.listening(app, state, req.settings.Lazy) },
	}, nil
}

// managerStarter starts Octane's FrankenPHP manager as serve.OctaneFrankenPHP
// does, with its shim directories in the app's runtime directory; nil for
// every other server.
func managerStarter(
	env *Env, root string, profile serve.Profile,
) func(context.Context, procgroup.Spec) (*procgroup.Group, error) {
	if !profile.FrankenPHPManager {
		return nil
	}

	return func(ctx context.Context, spec procgroup.Spec) (*procgroup.Group, error) {
		executable, err := ownExecutable()
		if err != nil {
			return nil, err
		}

		scratch, err := runtimeDir(env, root)
		if err != nil {
			return nil, err
		}

		return serve.OctaneFrankenPHP{
			Start:      env.process.groups.start,
			Executable: executable,
			Scratch:    scratch,
			Grace:      defaultGrace,
		}.Run(ctx, spec)
	}
}

func serveSpec(env *Env, root string, profile serve.Profile, extra []string) func(serve.Options) procgroup.Spec {
	return func(options serve.Options) procgroup.Spec {
		var argv []string
		if profile.Managed() {
			argv = slices.Concat(profile.Argv(options), extra)
		}

		return childSpec(env, root, argv, profile.Env(options))
	}
}

func (f *serveFlags) settings(flags *pflag.FlagSet, file devconfig.Serve) devconfig.Serve {
	if flags.Changed(serverFlag) {
		file.Server = f.server
	}

	if flags.Changed(onChangeFlag) {
		file.OnChange = f.onChange
	}

	if flags.Changed(workersFlag) {
		file.Workers = f.workers
	}

	return file
}

func serverSource(flags *pflag.FlagSet, server devconfig.Server) string {
	if flags.Changed(serverFlag) {
		return "--" + serverFlag + " " + string(server)
	}

	return configSource(server)
}

func configSource(server devconfig.Server) string {
	if server == devconfig.ServerAuto {
		return ""
	}

	return serve.InConfig("serve.server")
}

func (p servePlan) part() plannedPart {
	state := rundir.Starting(serveName)
	state.Profile = p.profile.Name

	if !p.profile.Managed() {
		return plannedPart{
			parts: []rundir.Part{state},
			run: func(ctx context.Context, outputs partOutputs, feed stack.Feed) error {
				return p.reloadOnChange(ctx, outputs(serveName), feed)
			},
		}
	}

	state.Host, state.Port, state.URL = p.options.Host, p.options.Port, serve.HTTPScheme+p.options.Address()

	return p.listen(state).part(func(server serve.Listen) partRunner {
		at := p.at(server)

		return func(ctx context.Context, outputs partOutputs, feed stack.Feed) error {
			return at.serve(ctx, outputs(serveName), feed)
		}
	})
}

func (p servePlan) at(server serve.Listen) servePlan {
	p.options.Listen = server
	p.command.spec = p.specAt(p.options)

	return p
}

func (p servePlan) serve(ctx context.Context, out Output, feed stack.Feed) error {
	workers := ""
	if p.profile.Workers {
		workers = ", " + strconv.Itoa(p.options.Workers) + " workers"
	}

	out.Statusf("serving with %s on %s%s%s, %s (%s)", p.profile.Name, serve.HTTPScheme, p.options.Address(), workers,
		changePhrase(p.profile.OnChange(watch.Code)), p.reason)

	events := newEventSink(out)
	command := p.command
	command.onChange = serve.OnChange(p.reloader(out, events.emit))

	return command.runEmitting(ctx, out, feed, events)
}

func (p servePlan) reloadOnChange(ctx context.Context, out Output, feed stack.Feed) error {
	out.Statusf("watching for changes, %s with %s (%s)", changePhrase(p.profile.OnChange(watch.Code)),
		strings.Join(p.profile.Reload(p.options), " "), p.reason)

	ctx, cancel := context.WithCancel(ctx)
	restarts, answering := answered(ctx, feed.Restarts)

	defer func() {
		cancel()
		answering.Wait()
	}()

	events := newEventSink(out)
	events.emit(partEvent(p.command.clock, supervise.Started, serveName))
	err := serve.WatchReload(ctx, feed.Changes, restarts, p.reloader(out, events.emit))
	events.emit(partEvent(p.command.clock, supervise.Stopped, serveName))

	return errors.Join(err, events.err)
}

func (p servePlan) reloader(out Output, events func(supervise.Event)) serve.Reloader {
	var argv []string
	if p.profile.Reload != nil {
		argv = p.profile.Reload(p.options)
	}

	spec := p.command.spec
	spec.Argv = nil
	spec.Stdout = out.ChildStdout()
	spec.Stderr = out.ChildStderr()

	return serve.Reloader{
		React:  p.profile.OnChange,
		Argv:   argv,
		Run:    serve.GroupRunner(p.command.groups.start, spec, p.command.grace),
		Name:   p.command.name,
		Now:    p.command.clock.Now,
		Events: events,
	}
}

func changePhrase(reaction serve.Reaction) string {
	switch reaction {
	case serve.Nothing:
		return "nothing to reload on change"
	case serve.Reload:
		return "reload on change"
	case serve.Restart:
		return "restart on change"
	}

	return string(reaction) + " on change"
}

func joinNonEmpty(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), ", ")
}

type enumFlag[T ~string] struct {
	value   *T
	allowed []T
}

func (f *enumFlag[T]) String() string { return string(*f.value) }

func (f *enumFlag[T]) Type() string {
	names := make([]string, len(f.allowed))
	for i, value := range f.allowed {
		names[i] = string(value)
	}

	return strings.Join(names, enumSep)
}

func (f *enumFlag[T]) Set(value string) error {
	if !slices.Contains(f.allowed, T(value)) {
		return fmt.Errorf("%w %q, want one of %s", errInvalidValue, value, f.Type())
	}

	*f.value = T(value)

	return nil
}
