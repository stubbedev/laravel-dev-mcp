package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/procgroup"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/watch"
	"github.com/stubbedev/laraveld/internal/watchshare"
	"github.com/stubbedev/laraveld/version"
)

const (
	childMarker  = "LARAVELD=1"
	defaultGrace = 5 * time.Second
	watchFlag    = "watch"
	noWatchFlag  = "no-watch"
	nameFlag     = "name"
	runName      = "run"
	graceFlag    = "grace"
	noWatchUsage = "do not watch files; restart only after a crash"
)

var (
	errNoChildCommand  = errors.New("expected -- <command> [args...]")
	errWatchAndNoWatch = errors.New("--" + watchFlag + " and --" + noWatchFlag + " cannot be combined")
	errNegativeGrace   = errors.New("--" + graceFlag + " must not be negative")
	errPortUnset       = errors.New("is not set in the app's .env or environment, and port gives no default")
)

type runFlags struct {
	watch   []string
	noWatch bool
	name    string
	grace   time.Duration
}

type partOutputs func(name string) Output

type plannedPart struct {
	parts []rundir.Part
	run   partRunner
}

type watchSet struct {
	include []string
	exclude []string
}

// watchSwitch is the --no-watch flag of a command that watches the app's
// watch set unless it is given.
type watchSwitch struct {
	off bool
}

type supervisedCommand struct {
	name     string
	spec     procgroup.Spec
	groups   *groupSet
	onChange func(context.Context, watch.Batch, *procgroup.Group) supervise.Action
	grace    time.Duration
	clock    clock.Clock
	starter  func(context.Context, procgroup.Spec) (*procgroup.Group, error)
}

func newRunCmd(env *Env) *cobra.Command {
	var flags runFlags

	cmd := new(cobra.Command)
	cmd.Use = runName + " [flags] -- <command> [args...]"
	cmd.Short = "Keep a command running, restarting it on code changes"
	cmd.Long = "Run a command in the Laravel app's root as its own process group and keep it running: restart it " +
		"when the app's files change, and after a crash with a growing delay.\n" +
		"After repeated crashes it waits for the next change, or without watching exits 1.\n\n" +
		"The command gets the caller's environment plus " + childMarker + ". By default it watches " +
		strings.Join(watch.LaravelDefaults.Include, ", ") + ", and the " + laravel.SpecificEnvFile("<name>") +
		" that --env or $APP_ENV selects.\nSIGINT, SIGTERM or SIGHUP stops the whole group, waiting --" + graceFlag +
		" before SIGKILL, and exits 0."
	cmd.Example = "  " + version.Name + " run -- php artisan schedule:work\n" +
		"  " + version.Name + " run -- php artisan horizon\n" +
		"  " + version.Name + " run --watch app --watch config -- php artisan app:consume-events"
	cmd.Args = childCommandArgs
	cmd.RunE = func(cmd *cobra.Command, args []string) error { return flags.run(cmd, env, args) }

	flags.register(cmd.Flags())

	return cmd
}

func (f *runFlags) register(flags *pflag.FlagSet) {
	flags.StringArrayVar(&f.watch, watchFlag, nil,
		"watch this path relative to the app root instead of the default set; repeatable")
	flags.BoolVar(&f.noWatch, noWatchFlag, false, noWatchUsage)
	flags.StringVar(&f.name, nameFlag, "", "name in status lines and events; default: the command's base name")
	flags.DurationVar(&f.grace, graceFlag, defaultGrace, "how long a stop waits after SIGTERM before SIGKILL")
}

func (f *runFlags) run(cmd *cobra.Command, env *Env, argv []string) error {
	if f.noWatch && len(f.watch) > 0 {
		return usageError(cmd, errWatchAndNoWatch)
	}

	if f.grace < 0 {
		return usageError(cmd, errNegativeGrace)
	}

	root, err := env.Root()
	if err != nil {
		return err
	}

	command := supervisedCommand{
		name:     cmp.Or(f.name, filepath.Base(argv[0])),
		spec:     childSpec(env, root, argv, nil),
		groups:   env.process.groups,
		clock:    env.process.clock,
		onChange: nil,
		grace:    f.grace,
		starter:  nil,
	}
	envFile := laravel.SelectEnvFile(root, env.EnvName(), env.processEnv())
	watching := watchSet{include: f.include(envFile), exclude: watch.LaravelDefaults.Exclude}

	return runPart(cmd.Context(), env, partRun{root: root, command: runName, watching: watching, part: command.part()})
}

func (f *runFlags) include(envFile string) []string {
	switch {
	case f.noWatch:
		return nil
	case len(f.watch) > 0:
		return f.watch
	default:
		return withEnvFile(watch.LaravelDefaults.Include, envFile)
	}
}

func childCommandArgs(cmd *cobra.Command, args []string) error {
	if cmd.ArgsLenAtDash() != 0 || len(args) == 0 {
		return usageError(cmd, errNoChildCommand)
	}

	return nil
}

func withEnvFile(include []string, envFile string) []string {
	if envFile == laravel.DotEnv || slices.Contains(include, envFile) {
		return include
	}

	return append(slices.Clip(include), envFile)
}

func processPart(env *Env, app loadedApp, name string, process devconfig.Process) (plannedPart, error) {
	state := rundir.Starting(name)

	if process.Listens() {
		port, err := processPort(app.env, process)
		if err != nil {
			return plannedPart{}, invalid(fmt.Errorf("processes.%s: %w", name, err))
		}

		state.Host, state.Port = serve.DefaultHost, port
		state.URL = cmp.Or(process.ExpandedURL(state.Host, port), serve.HTTPScheme+state.Address())
	}

	return env.listening(app, state, process.Lazy).part(func(server serve.Listen) partRunner {
		return processCommand(env, app.root, name, process, server).runner()
	}), nil
}

func processPort(appEnv func(string) string, process devconfig.Process) (int, error) {
	if process.PortEnv == "" {
		return int(process.Port), nil
	}

	port, err := resolvePort(0, appEnv, []string{process.PortEnv}, int(process.Port))
	if err != nil {
		return 0, err
	}

	if port == 0 {
		return 0, fmt.Errorf("port_env %s: %w", process.PortEnv, errPortUnset)
	}

	return port, nil
}

func processCommand(env *Env, root, name string, process devconfig.Process, listen serve.Listen) supervisedCommand {
	argv, extraEnv := process.Expanded(listen.Host, listen.Port)
	if process.Listens() {
		extraEnv = append(extraEnv, serve.CommandEnv(listen.Port)...)
	}

	return supervisedCommand{
		name:     name,
		spec:     childSpec(env, filepath.Join(root, process.Cwd), argv, extraEnv),
		groups:   env.process.groups,
		clock:    env.process.clock,
		onChange: nil,
		grace:    defaultGrace,
		starter:  nil,
	}
}

type partRun struct {
	root     string
	command  string
	watching watchSet
	part     plannedPart
}

func runPart(ctx context.Context, env *Env, run partRun) error {
	return withDevSession(ctx, env, devOwner{root: run.root, command: run.command, parts: run.part.parts},
		func(ctx context.Context, dev *devSession) error {
			err := checkListening(ctx, run.part.parts)
			if err != nil {
				return err
			}

			ctx, cancel := context.WithCancel(ctx)
			defer cancel()

			base := env.Output()

			changes, err := run.watching.start(ctx, env, run.root)
			if err != nil {
				return err
			}

			outputs := dev.partOutputs(func(string) Output { return base })

			return run.part.run(ctx, outputs, stack.Feed{Changes: changes, Restarts: dev.restarts})
		})
}

func checkListening(ctx context.Context, parts []rundir.Part) error {
	for _, part := range parts {
		if part.Port == 0 {
			continue
		}

		err := checkPortFree(ctx, part.Host, part.Port)
		if err != nil {
			return fmt.Errorf("%s: %w", part.Name, err)
		}
	}

	return nil
}

func (w *watchSwitch) register(flags *pflag.FlagSet, usage string) {
	flags.BoolVar(&w.off, noWatchFlag, false, usage)
}

func (w *watchSwitch) of(app loadedApp) watchSet {
	if w.off {
		return watchSet{include: nil, exclude: nil}
	}

	return app.watching()
}

// start subscribes to the watcher every command running for the app at root
// with the same watch set shares, starting it when none runs.
func (w watchSet) start(ctx context.Context, env *Env, root string) (<-chan watch.Batch, error) {
	if w.include == nil {
		return nil, nil //nolint:nilnil // a nil channel is the feed of a part that does not watch, as stack.Feed documents
	}

	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve the app root %s: %w", root, err)
	}

	options := watch.Options{
		Root:     resolved,
		Include:  w.include,
		Exclude:  w.exclude,
		Debounce: watch.LaravelDefaults.Debounce,
	}

	home, err := rundir.StateHome(env.process.getenv)
	if err != nil {
		return nil, err //nolint:wrapcheck // rundir says what it looked for
	}

	dir, err := rundir.Dir(home, resolved)
	if err != nil {
		return nil, err //nolint:wrapcheck // rundir names the root
	}

	place, err := rundir.Watcher(dir, watchshare.Key(options))
	if err != nil {
		return nil, err //nolint:wrapcheck // rundir names the socket
	}

	changes, err := watchshare.Subscribe(
		ctx,
		watchshare.Request{Options: options, Place: place},
		env.process.spawnWatcher,
	)
	if err != nil {
		return nil, fmt.Errorf("watch %s: %w", root, err)
	}

	return changes, nil
}

func (c supervisedCommand) part() plannedPart {
	return plannedPart{parts: []rundir.Part{rundir.Starting(c.name)}, run: c.runner()}
}

func (c supervisedCommand) runner() partRunner {
	return func(ctx context.Context, outputs partOutputs, feed stack.Feed) error {
		return c.run(ctx, outputs(c.name), feed)
	}
}

func (c supervisedCommand) run(ctx context.Context, out Output, feed stack.Feed) error {
	return c.runEmitting(ctx, out, feed, newEventSink(out))
}

func (c supervisedCommand) runEmitting(ctx context.Context, out Output, feed stack.Feed, events *eventSink) error {
	spec := c.spec
	spec.Stdout = out.ChildStdout()

	ctx, cancel := context.WithCancel(ctx)
	restarts, answering := answered(ctx, feed.Restarts)

	defer func() {
		cancel()
		answering.Wait()
	}()

	runErr := supervise.Run(ctx, supervise.Process{
		Name: c.name,
		Start: func(ctx context.Context, stderr io.Writer) (*procgroup.Group, error) {
			started := spec
			started.Stderr = stderr

			if c.starter != nil {
				return c.starter(ctx, started)
			}

			return c.groups.start(started)
		},
		Stderr:   out.ChildStderr(),
		Changes:  feed.Changes,
		OnChange: c.onChange,
		Restarts: restarts,
		Grace:    c.grace,
		Events:   events.emit,
	}, c.clock)

	return errors.Join(runErr, events.err)
}

type eventSink struct {
	out Output
	err error
}

func newEventSink(out Output) *eventSink {
	return &eventSink{out: out, err: nil}
}

func (s *eventSink) emit(event supervise.Event) {
	s.report(event)
}

func (s *eventSink) report(event fmt.Stringer) {
	s.err = cmp.Or(s.err, s.out.Event(event))
}

// answered passes on each request of restarts as the channel to close once
// it is answered, until ctx ends; then a request taken but not passed on is
// answered at once. The WaitGroup is done once it has stopped.
func answered(ctx context.Context, restarts <-chan stack.Restart) (<-chan chan<- struct{}, *sync.WaitGroup) {
	out := make(chan chan<- struct{})
	answering := new(sync.WaitGroup)

	answering.Go(func() {
		for {
			var restart stack.Restart

			select {
			case <-ctx.Done():
				return
			case restart = <-restarts:
			}

			select {
			case <-ctx.Done():
				close(restart.Done)

				return
			case out <- restart.Done:
			}
		}
	})

	return out, answering
}

func childSpec(env *Env, dir string, argv, extraEnv []string) procgroup.Spec {
	return procgroup.Spec{
		Argv:   argv,
		Dir:    dir,
		Env:    slices.Concat(env.process.environ(), extraEnv, []string{childMarker}),
		Stdout: nil,
		Stderr: nil,
	}
}

func partEvent(clk clock.Clock, kind supervise.Kind, name string) supervise.Event {
	return supervise.NewEvent(clk.Now(), kind, name)
}
