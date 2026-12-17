package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/queue/scaling"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/watch"
	"github.com/stubbedev/laraveld/internal/ws"
	"github.com/stubbedev/laraveld/version"
)

const (
	upName     = "up"
	onlyFlag   = "only"
	exceptFlag = "except"
)

var (
	errPortClash   = errors.New("both listen on port")
	errUnknownKind = errors.New("unknown part kind")
)

type plannedUnit struct {
	plannedPart

	parts []stack.Part
}

type upFlags struct {
	only   []string
	except []string
	open   openSwitch
}

func newUpCmd(env *Env) *cobra.Command {
	var flags upFlags

	cmd := new(cobra.Command)
	cmd.Use = upName + " [--" + onlyFlag + " name,...] [--" + exceptFlag + " name,...] [--" + openFlag + "]"
	cmd.Short = "Run the whole stack in one foreground command"
	cmd.Long = "Run every part of the app's local stack at once, each as its own command would: " + serveName +
		"; " + queueName + ":<group> per queue group unless the queue connection's driver runs no worker (" +
		driversWith(scaling.None) + "), and on a " + string(queue.DriverFailover) + " connection " + queueName +
		":<group>:<connection> per group and listed connection that runs workers; " + wsName +
		" when the app has a websocket server; each of processes in " + devconfig.FileName + "; and " +
		stack.ViteName + ", the package.json dev script with the package manager of the lockfile, unless " +
		"processes." + stack.ViteName + " replaces it.\n\n" +
		"--" + onlyFlag + " and --" + exceptFlag + " take part names; " + queueName + " selects every group. " +
		"Every port is resolved before anything starts, and two parts on one port is an error. $" + serve.PortVar +
		" is the app's public port and sets " + serveName + "'s port only; " + wsName + " listens on " + ws.PortEnv +
		", else " + strconv.Itoa(ws.DefaultPort) + ". Every part but " + serveName + " runs without $" + serve.PortVar +
		", so a process that reads it cannot bind " + serveName + "'s port; a process with a port gets that one. " +
		"A part that gives up stays down until the next change while the others run.\n" + lazyHelp() + "\n" +
		openHelp() + "\n" +
		"Output is prefixed with the part's name; with --" + jsonFlag + ", lifecycle events are JSON lines on stdout and " +
		"the parts' output goes to stderr.\nSIGINT, SIGTERM or SIGHUP stops every part and exits 0; a second one " +
		"kills what is left and exits 130. A part runs in one command per app: " + upName + " or the part's own " +
		"command; a second one for it exits 1."
	cmd.Example = "  " + version.Name + " " + upName + "\n" +
		"  " + version.Name + " " + upName + " --" + exceptFlag + " " + stack.ViteName + "\n" +
		"  " + version.Name + " " + upName + " --" + onlyFlag + " " + serveName + "," + queueName + "\n" +
		"  " + version.Name + " " + upName + " --" + openFlag
	cmd.Args = noArgs
	cmd.RunE = func(cmd *cobra.Command, _ []string) error { return flags.run(cmd, env) }

	flags.register(cmd.Flags())

	return cmd
}

func (f *upFlags) register(flags *pflag.FlagSet) {
	flags.StringSliceVar(&f.only, onlyFlag, nil, "run only these parts")
	flags.StringSliceVar(&f.except, exceptFlag, nil, "run every part but these")
	f.open.register(flags)
}

func (f *upFlags) run(cmd *cobra.Command, env *Env) error {
	app, err := env.loadApp()
	if err != nil {
		return err
	}

	request, err := f.open.request(app.cfg)
	if err != nil {
		return usageError(cmd, err)
	}

	parts, err := stack.Plan(app.project, app.cfg, app.groups, f.only, f.except)
	if err != nil {
		return fmt.Errorf("plan the stack: %w", err)
	}

	units, err := planUnits(env, app, stack.Bundle(parts))
	if err != nil {
		return err
	}

	var states []rundir.Part
	for _, unit := range units {
		states = append(states, unit.plannedPart.parts...)
	}

	opening, err := browserOpening(env, request, parts, states)
	if err != nil {
		return usageError(cmd, err)
	}

	return withDevSession(cmd.Context(), env, devOwner{root: app.root, command: upName, parts: states},
		func(ctx context.Context, dev *devSession) error {
			err := checkListeners(ctx, states)
			if err != nil {
				return err
			}

			return runStack(ctx, env, app, dev, stackRun{units: units, opening: opening})
		})
}

// browserOpening is what up opens for request among parts, whose states are
// states, or nil for nothing; a part open in laraveld.yaml names that does
// not run is not opened, which a status line says.
func browserOpening(env *Env, request *openRequest, parts []stack.Part, states []rundir.Part) (*browserOpen, error) {
	if request == nil {
		return nil, nil //nolint:nilnil // nil is opening nothing
	}

	target, err := request.target(parts, states)

	switch {
	case errors.Is(err, errNotInRun) && request.source == openSetting:
		env.Output().Statusf("not opening: %v", err)

		return nil, nil //nolint:nilnil // nil is opening nothing
	case err != nil:
		return nil, err
	}

	return &browserOpen{part: target, open: env.process.openURL, clock: env.process.clock}, nil
}

func planUnits(env *Env, app loadedApp, bundles [][]stack.Part) ([]plannedUnit, error) {
	units := make([]plannedUnit, 0, len(bundles))

	for _, parts := range bundles {
		planned, err := planUnit(env.inheritedBy(parts[0]), app, parts)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", strings.Join(stack.Names(parts), ", "), err)
		}

		units = append(units, plannedUnit{plannedPart: planned, parts: parts})
	}

	return units, nil
}

func (e *Env) inheritedBy(part stack.Part) *Env {
	scoped := *e
	scoped.process.getenv = func(key string) string {
		if !part.Inherits(key) {
			return ""
		}

		return e.process.getenv(key)
	}
	scoped.process.environ = func() []string {
		return slices.DeleteFunc(slices.Clone(e.process.environ()), func(entry string) bool {
			key, _, _ := strings.Cut(entry, "=")

			return !part.Inherits(key)
		})
	}

	return &scoped
}

func planUnit(env *Env, app loadedApp, parts []stack.Part) (plannedPart, error) {
	part := parts[0]

	switch part.Kind {
	case stack.Serve:
		plan, err := planServe(env, app, configuredServe(app.cfg.Serve))
		if err != nil {
			return plannedPart{}, err
		}

		return plan.part(), nil
	case stack.Queue:
		return planQueueUnit(env, app, parts)
	case stack.WebSocket:
		plan, err := planWS(env, app, part.WS, stackWS())
		if err != nil {
			return plannedPart{}, err
		}

		return plan.part(), nil
	case stack.Process:
		return processPart(env, app, part.Name, part.Process), nil
	}

	return plannedPart{}, fmt.Errorf("%w %d", errUnknownKind, part.Kind)
}

func planQueueUnit(env *Env, app loadedApp, parts []stack.Part) (plannedPart, error) {
	names := make([]string, len(parts))
	for i, part := range parts {
		names[i] = part.Group
	}

	cfg, err := app.queueConfig()
	if err != nil {
		return plannedPart{}, err
	}

	groups, err := selectGroups(names, cfg)
	if err != nil {
		return plannedPart{}, err
	}

	plan, err := planQueue(env, app, cfg, queueRequest{
		connection: "",
		groups:     groups,
		parts:      stack.Names(parts),
		grace:      queueGrace,
		wake:       cfg.Wake,
	})
	if err != nil {
		return plannedPart{}, err
	}

	return plan.part(), nil
}

func checkListeners(ctx context.Context, parts []rundir.Part) error {
	owners := map[int]string{}

	for _, part := range parts {
		if part.Port == 0 {
			continue
		}

		if owner, taken := owners[part.Port]; taken {
			return &ConflictError{
				Advice: noAdvice(),
				Err:    fmt.Errorf("%s and %s %w %d", owner, part.Name, errPortClash, part.Port),
			}
		}

		owners[part.Port] = part.Name
	}

	return checkListening(ctx, parts)
}

// stackRun is what up runs: units, and opening, when not nil, once its part
// is up.
type stackRun struct {
	units   []plannedUnit
	opening *browserOpen
}

// startOpening opens r.opening's part, if any, once dev's state has it up;
// the WaitGroup is done once that is over.
func (r stackRun) startOpening(ctx context.Context, out Output, dev *devSession) *sync.WaitGroup {
	opened := new(sync.WaitGroup)
	if r.opening == nil {
		return opened
	}

	opened.Go(func() {
		r.opening.run(ctx, out, func(name string) (rundir.Part, bool) {
			return dev.session.State().State().Find(name)
		})
	})

	return opened
}

func runStack(ctx context.Context, env *Env, app loadedApp, dev *devSession, run stackRun) error {
	var parts []stack.Part
	for _, unit := range run.units {
		parts = append(parts, unit.parts...)
	}

	names := stack.Names(parts)
	outputs := env.Output().observedBy(dev.observe).forStack(names)
	lifecycle := outputs.lifecycle
	outputOf := dev.partOutputs(outputs.part)

	units := make([]stack.Unit, len(run.units))
	for i, unit := range run.units {
		units[i] = stack.Unit{
			Parts: unit.parts,
			Run:   func(ctx context.Context, feed stack.Feed) error { return unit.run(ctx, outputOf, feed) },
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var changes <-chan watch.Batch

	if slices.ContainsFunc(parts, func(part stack.Part) bool { return part.Watch }) {
		var err error

		changes, err = app.watching().start(ctx, app.root, lifecycle)
		if err != nil {
			return errors.Join(err, outputs.close())
		}
	}

	lifecycle.Statusf("running %s", strings.Join(names, ", "))

	opened := run.startOpening(ctx, lifecycle, dev)

	var (
		recording sync.Mutex
		eventErr  error
	)

	runErr := stack.Run(ctx, units, stack.Deps{
		Feed: stack.Feed{Changes: changes, Restarts: dev.restarts},
		Report: func(event stack.Event) {
			err := lifecycle.Event(event)

			recording.Lock()
			defer recording.Unlock()

			eventErr = cmp.Or(eventErr, err)
		},
		Clock: env.process.clock,
	})

	cancel()
	opened.Wait()

	return errors.Join(runErr, eventErr, outputs.close())
}
