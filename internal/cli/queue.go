package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/procgroup"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/queue/scaling"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/version"
)

const (
	queueName      = stack.QueueName
	adHocGroup     = devconfig.DefaultGroupName
	queueGrace     = 30 * time.Second
	queuesFlag     = "queues"
	minFlag        = "min"
	maxFlag        = "max"
	connectionFlag = "connection"
	noWakeFlag     = "no-wake"
	settingWordSep = "_"
	flagWordSep    = "-"
	adHocUsage     = "ad-hoc group: "
	wakeLost       = "watch redis for pushes"
)

var (
	errGroupsAndAdHoc = errors.New("group names and the ad-hoc group flags cannot be combined")
	errNothingToRun   = errors.New("nothing to run")
)

type queueFlags struct {
	group      devconfig.Group
	adHoc      []groupFlag
	connection string
	noWatch    watchSwitch
	noWake     bool
	grace      time.Duration
}

type groupFlag struct {
	devconfig.GroupSetting

	name string
}

type namedGroup struct {
	name string
	cfg  devconfig.Group
}

type queueRequest struct {
	connection string
	groups     []namedGroup
	// parts keeps only the parts of these names; nil keeps every part.
	parts []string
	grace time.Duration
	wake  bool
}

type queuePlan struct {
	project *laravel.Project
	conns   []connectionPlan
	starts  *groupSet
	grace   time.Duration
	wake    bool
	claims  rundir.Claims
	clock   clock.Clock
}

// connectionPlan is the groups that run on one queue connection of
// resolved and how their workers start.
type connectionPlan struct {
	resolved queue.Resolved
	groups   []queue.Group
	workers  queue.Workers
	spec     procgroup.Spec
}

type groupEvent struct {
	queue.Event

	Name string `json:"name"`
}

func newQueueCmd(env *Env) *cobra.Command {
	flags := newQueueFlags()

	cmd := new(cobra.Command)
	cmd.Use = queueName + " [group...]"
	cmd.Short = "Run queue workers, scaled to the backlog and down to zero"
	cmd.Long = "Run queue:work workers per queue group, as many as the backlog needs and none while idle.\n\n" +
		"With group names, run those groups of " + devconfig.FileName + "; without, all of its groups. With none " +
		"configured, an app with " + laravel.HorizonPackage + " gets one group per supervisor of " +
		queue.HorizonConfigFile() + " merged over " + queue.HorizonPackageConfigFile() +
		" (alone when the config is not published) for its environment, any other one group " + strconv.Quote(adHocGroup) +
		" on the connection's default queue. A connection whose driver runs no worker (" + driversWith(scaling.None) +
		") has nothing to run: the command says why and exits 1. A driver laraveld has no probe for (it has one for " +
		driversWith(
			scaling.Auto,
		) + "; not for a package's driver) runs each group's min workers, at " +
		"least one, without autoscaling or wake, says so once at start, and marks its status " +
		strconv.Quote(string(scaling.Fixed)) + "; " + strings.Join(devconfig.AutoscalingKeys(), ", ") +
		" have no effect there, and a group that sets them is warned about. A " + string(queue.DriverFailover) +
		" connection pushes to the first of its connections that takes a job, so each group runs on every " +
		"connection it lists, as that connection's driver allows, as the part " + queueName +
		":<group>:<connection>.\n" +
		"Every group setting is a flag too (" + flagList(flags.adHoc) + "); any of them defines one ad-hoc group " +
		strconv.Quote(adHocGroup) + " instead, the settings it does not give at their defaults.\n\n" +
		"With the redis driver, a push to a watched queue starts the first worker at once and idle groups read " +
		"their backlog every " + queue.WakeIdlePoll.String() + ", unless --" + noWakeFlag + " or queue.wake is false.\n" +
		"A code change drains every worker (it finishes its current job) unless --" + noWatchFlag + ". " +
		"Workers get " + childMarker + ".\nSIGINT, SIGTERM or SIGHUP sends SIGTERM to every worker, waits --" + graceFlag +
		", kills what is left and exits 0."
	cmd.Example = "  " + version.Name + " " + queueName + "\n" +
		"  " + version.Name + " " + queueName + " default mail\n" +
		"  " + version.Name + " " + queueName + " --" + queuesFlag + " default,mail --" + maxFlag + " 3"
	cmd.Args = cobra.ArbitraryArgs
	cmd.RunE = func(cmd *cobra.Command, args []string) error { return flags.run(cmd, env, args) }

	flags.register(cmd.Flags())

	return cmd
}

func driversWith(mode scaling.Mode) string {
	drivers := queue.DriversWith(mode)

	names := make([]string, len(drivers))
	for i, driver := range drivers {
		names[i] = string(driver)
	}

	return strings.Join(names, ", ")
}

func newQueueFlags() *queueFlags {
	flags := new(queueFlags)
	flags.group = devconfig.DefaultGroup()
	flags.adHoc = groupFlags(&flags.group)

	return flags
}

func groupFlags(group *devconfig.Group) []groupFlag {
	settings := devconfig.GroupSettings(group)

	flags := make([]groupFlag, len(settings))
	for i, setting := range settings {
		flags[i] = groupFlag{GroupSetting: setting, name: strings.ReplaceAll(setting.Key, settingWordSep, flagWordSep)}
	}

	return flags
}

func flagList(flags []groupFlag) string {
	names := make([]string, len(flags))
	for i, flag := range flags {
		names[i] = "--" + flag.name
	}

	return strings.Join(names, ", ")
}

func (f *queueFlags) register(flags *pflag.FlagSet) {
	for _, flag := range f.adHoc {
		registered := flags.VarPF(flag.Value, flag.name, "", adHocUsage+flagUsage(flag.Description))
		if flag.Value.IsBool() {
			registered.NoOptDefVal = strconv.FormatBool(true)
		}
	}

	flags.StringVar(
		&f.connection,
		connectionFlag,
		"",
		"the queue connection; default: queue.connection of "+devconfig.FileName+
			", else the app's "+queue.DefaultConnectionKey,
	)
	f.noWatch.register(flags, "do not drain workers on code changes")
	flags.BoolVar(&f.noWake, noWakeFlag, false,
		"poll on the group's interval instead of starting workers as Redis announces pushes")
	flags.DurationVar(&f.grace, graceFlag, queueGrace, "how long shutdown waits after SIGTERM before SIGKILL")
}

func flagUsage(description string) string {
	sentence := strings.TrimSuffix(description, ".")

	return strings.ToLower(sentence[:1]) + sentence[1:]
}

func (f *queueFlags) run(cmd *cobra.Command, env *Env, args []string) error {
	if f.grace < 0 {
		return usageError(cmd, errNegativeGrace)
	}

	given := f.adHocGiven(cmd.Flags())
	if len(given) > 0 && len(args) > 0 {
		return usageError(cmd, fmt.Errorf("%w: %s", errGroupsAndAdHoc, flagList(given)))
	}

	app, err := env.loadApp()
	if err != nil {
		return err
	}

	plan, err := f.plan(cmd, env, app, args)
	if err != nil {
		return err
	}

	return runPart(
		cmd.Context(),
		env,
		partRun{root: app.root, command: queueName, watching: f.noWatch.of(app), part: plan.part()},
	)
}

func (f *queueFlags) adHocGiven(flags *pflag.FlagSet) []groupFlag {
	return slices.DeleteFunc(slices.Clone(f.adHoc), func(flag groupFlag) bool { return !flags.Changed(flag.name) })
}

func (f *queueFlags) plan(cmd *cobra.Command, env *Env, app loadedApp, args []string) (queuePlan, error) {
	if len(f.adHocGiven(cmd.Flags())) > 0 {
		return f.planAdHoc(cmd, env, app)
	}

	return f.planGroups(env, app, args)
}

func (f *queueFlags) planGroups(env *Env, app loadedApp, args []string) (queuePlan, error) {
	cfg, err := app.queueConfig()
	if err != nil {
		return queuePlan{}, err
	}

	named, err := selectGroups(args, cfg)
	if err != nil {
		return queuePlan{}, err
	}

	return planQueue(env, app, cfg, f.request(cfg, named))
}

func (f *queueFlags) planAdHoc(cmd *cobra.Command, env *Env, app loadedApp) (queuePlan, error) {
	cfg, err := app.queueConfig()
	if err != nil {
		return queuePlan{}, err
	}

	group, err := f.group.WithQueuesFrom(queue.AppFileReader(app.project))
	if err != nil {
		return queuePlan{}, flagError(cmd, err, f.adHocPointers())
	}

	named := []namedGroup{{name: adHocGroup, cfg: group}}

	plan, err := planQueue(env, app, cfg, f.request(cfg, named))
	if err != nil {
		return queuePlan{}, flagError(cmd, err, f.adHocPointers())
	}

	return plan, nil
}

func (f *queueFlags) request(cfg devconfig.Queue, named []namedGroup) queueRequest {
	return queueRequest{
		connection: f.connection,
		groups:     named,
		parts:      nil,
		grace:      f.grace,
		wake:       cfg.Wake && !f.noWake,
	}
}

func (f *queueFlags) adHocPointers() map[string]string {
	pointers := make(map[string]string, len(f.adHoc))
	for _, flag := range f.adHoc {
		pointers[flag.Pointer()] = flag.name
	}

	return pointers
}

func planQueue(env *Env, app loadedApp, cfg devconfig.Queue, req queueRequest) (queuePlan, error) {
	resolved, err := queue.Resolve(
		app.project,
		queue.ConnectionName(app.project, cmp.Or(req.connection, cfg.Connection)),
	)
	if err != nil {
		return queuePlan{}, fmt.Errorf("choose the queue connection: %w", err)
	}

	if idle := resolved.Idle(); idle != "" {
		return queuePlan{}, fmt.Errorf("%w: %s", errNothingToRun, idle)
	}

	command := cfg.Worker
	if command == nil {
		command = laravel.ArtisanCommand(app.php)
	}

	conns, err := planConnections(env, app.root, resolved, command, req)
	if err != nil {
		return queuePlan{}, err
	}

	stateHome, err := rundir.StateHome(env.process.getenv)
	if err != nil {
		return queuePlan{}, fmt.Errorf("locate the state directory: %w", err)
	}

	claims, err := rundir.NewClaims(stateHome, os.Getpid())
	if err != nil {
		return queuePlan{}, fmt.Errorf("record keyspace notification claims: %w", err)
	}

	return queuePlan{
		project: app.project,
		conns:   conns,
		starts:  env.process.groups,
		grace:   req.grace,
		wake:    req.wake,
		claims:  claims,
		clock:   env.process.clock,
	}, nil
}

// planConnections is one plan per connection of resolved that runs a part
// req keeps.
func planConnections(
	env *Env,
	root string,
	resolved queue.Resolved,
	command []string,
	req queueRequest,
) ([]connectionPlan, error) {
	conns := make([]connectionPlan, 0, len(resolved.Workers()))

	for _, conn := range resolved.Workers() {
		workers := queue.Workers{Command: command, Connection: conn, EnvName: env.EnvName()}

		planned, err := planConnection(env, root, resolved, workers, req)
		if err != nil {
			return nil, err
		}

		if len(planned.groups) > 0 {
			conns = append(conns, planned)
		}
	}

	if len(conns) == 0 {
		return nil, fmt.Errorf("%w: no queue part of %s is selected", errNothingToRun, strings.Join(req.parts, ", "))
	}

	return conns, nil
}

// planConnection is the groups of req on workers' connection whose parts req
// keeps, and the spec their workers start with.
func planConnection(
	env *Env,
	root string,
	resolved queue.Resolved,
	workers queue.Workers,
	req queueRequest,
) (connectionPlan, error) {
	var groups []queue.Group

	for _, named := range req.groups {
		group, err := queue.NewGroup(named.name, named.cfg, workers.Connection)
		if err != nil {
			return connectionPlan{}, fmt.Errorf("%s: %w", devconfig.FileName, err)
		}

		if req.parts == nil ||
			slices.Contains(req.parts, stack.QueuePartOn(resolved, group.Name(), workers.Connection)) {
			groups = append(groups, group)
		}
	}

	spec := childSpec(env, root, nil, nil)
	spec.Env = workers.Env(spec.Env)

	return connectionPlan{resolved: resolved, groups: groups, workers: workers, spec: spec}, nil
}

// partName is the name of the part running group.
func (c connectionPlan) partName(group queue.Group) string {
	return stack.QueuePartOn(c.resolved, group.Name(), c.workers.Connection)
}

func selectGroups(args []string, cfg devconfig.Queue) ([]namedGroup, error) {
	if len(args) == 0 {
		args = cfg.GroupNames()
	}

	groups := make([]namedGroup, 0, len(args))

	for _, name := range args {
		if slices.ContainsFunc(groups, func(g namedGroup) bool { return g.name == name }) {
			continue
		}

		group, err := cfg.Group(name)
		if err != nil {
			return nil, fmt.Errorf("select the queue groups: %w", err)
		}

		groups = append(groups, namedGroup{name: name, cfg: group})
	}

	return groups, nil
}

type repeatedError struct {
	last string
}

func (r *repeatedError) changed(err error) bool {
	text := err.Error()
	if text == r.last {
		return false
	}

	r.last = text

	return true
}

func (r *repeatedError) reset() { r.last = "" }

type queueOutput struct {
	mu      sync.Mutex
	outputs partOutputs
	status  Output
	err     error
}

func newQueueOutput(outputs partOutputs, status Output) *queueOutput {
	return &queueOutput{mu: sync.Mutex{}, outputs: outputs, status: status, err: nil}
}

func (o *queueOutput) event(part string, event queue.Event) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.err = cmp.Or(o.err, o.outputs(part).Event(groupEvent{Event: event, Name: part}))
}

func (o *queueOutput) wakeReleased(msg string) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.status.Statusf("%s: %s", queueName, msg)
}

func (o *queueOutput) wakeUnavailable(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.statusLine(err)
}

func (o *queueOutput) reportChanged(repeated *repeatedError, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if repeated.changed(err) {
		o.statusLine(err)
	}
}

func (o *queueOutput) forget(repeated *repeatedError) {
	o.mu.Lock()
	defer o.mu.Unlock()

	repeated.reset()
}

func (o *queueOutput) statusLine(err error) {
	o.status.Statusf("%s: %v", queueName, err)
}

// announce says, once, how every connection without a probe runs its
// workers, and which settings of its groups have no effect there.
func (o *queueOutput) announce(conns []connectionPlan) {
	o.mu.Lock()
	defer o.mu.Unlock()

	for _, conn := range conns {
		if _, probed := conn.workers.Connection.Probed(); probed {
			continue
		}

		o.status.Statusf("%s: %s", queueName, conn.workers.Connection.Route().Note())

		for _, group := range conn.groups {
			if ignored := group.Ignored(); len(ignored) > 0 {
				o.status.Statusf("%s: group %s sets %s, which have no effect with fixed workers",
					queueName, group.Name(), strings.Join(ignored, ", "))
			}
		}
	}
}

// pacing is how often an idle group reads its backlog: on its own poll
// interval, or stretched to queue.WakeIdlePoll while a wake source announces
// pushes.
type pacing int

const (
	pollOnInterval pacing = iota
	pollStretched
)

type groupRun struct {
	group    queue.Group
	part     string
	scaler   *queue.Scaler
	readings chan queue.Reading
	drains   chan struct{}
	idle     atomic.Bool
	polled   time.Time
	nextDue  time.Time
}

func (r *groupRun) emitTo(out *queueOutput, idled chan<- struct{}) func(queue.Event) {
	return func(event queue.Event) {
		out.event(r.part, event)

		if event.Status == nil {
			return
		}

		idle := event.Idle()
		if r.idle.Swap(idle) == idle {
			return
		}

		select {
		case idled <- struct{}{}:
		default:
		}
	}
}

func (r *groupRun) interval(pace pacing) time.Duration {
	if pace == pollStretched && r.idle.Load() {
		return max(queue.WakeIdlePoll, r.group.Poll())
	}

	return r.group.Poll()
}

func (r *groupRun) due(pace pacing) time.Time {
	next := r.polled.Add(r.interval(pace))
	if !r.nextDue.IsZero() && r.nextDue.Before(next) {
		return r.nextDue
	}

	return next
}

func (r *groupRun) polledAt(now time.Time, pace pacing, depths []queue.Depth) {
	beat := r.polled.Add(r.interval(pace))
	r.nextDue = earliestDue(depths, now)
	r.polled = now

	if !now.Before(beat) && now.Sub(beat) < r.interval(pace) {
		r.polled = beat
	}
}

func (r *groupRun) owns(queues []string) bool {
	return slices.ContainsFunc(r.group.Queues(), func(name string) bool { return slices.Contains(queues, name) })
}

func earliestDue(depths []queue.Depth, now time.Time) time.Time {
	var due time.Time

	for _, depth := range depths {
		if depth.NextDue.After(now) && (due.IsZero() || depth.NextDue.Before(due)) {
			due = depth.NextDue
		}
	}

	return due
}

type pollFeeds struct {
	wakes <-chan []string
	ended <-chan error
}

type poller struct {
	probe    queue.Probe
	runs     []*groupRun
	timeout  time.Duration
	out      *queueOutput
	clock    clock.Clock
	idled    <-chan struct{}
	probeErr repeatedError
	wakeErr  repeatedError
}

// drainTarget is the drain requests of the part called name.
type drainTarget struct {
	name   string
	drains chan<- struct{}
}

// queueUnit is the groups of one connection: their drain targets, and what
// runs them until ctx ends, calling fail when a group cannot go on.
type queueUnit struct {
	targets []drainTarget
	run     func(ctx context.Context, fail context.CancelFunc) error
}

func (p queuePlan) part() plannedPart {
	var parts []rundir.Part

	for _, conn := range p.conns {
		for _, group := range conn.groups {
			parts = append(parts, rundir.Starting(conn.partName(group)))
		}
	}

	return plannedPart{parts: parts, run: p.run}
}

func (p queuePlan) run(ctx context.Context, outputs partOutputs, feed stack.Feed) error {
	first := p.conns[0]
	out := newQueueOutput(outputs, outputs(first.partName(first.groups[0])))

	units, err := p.units(ctx, out)
	if err != nil {
		return err
	}

	out.announce(p.conns)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		running sync.WaitGroup
		targets []drainTarget
	)

	errs := make([]error, len(units))

	for slot, unit := range units {
		targets = append(targets, unit.targets...)

		running.Go(func() { errs[slot] = unit.run(ctx, cancel) })
	}

	dispatchErr := dispatch(ctx, feed, targets)

	cancel()
	running.Wait()

	stopErrs := make([]error, len(targets))
	for i, target := range targets {
		stopErrs[i] = outputs(target.name).Event(partEvent(p.clock, supervise.Stopped, target.name))
	}

	return errors.Join(dispatchErr, errors.Join(errs...), out.err, errors.Join(stopErrs...))
}

// units is one unit per connection: autoscaled on the probe of a probed
// connection, fixed otherwise. It opens every probe first, so a connection
// that cannot be read starts no worker anywhere.
func (p queuePlan) units(ctx context.Context, out *queueOutput) ([]queueUnit, error) {
	units := make([]queueUnit, 0, len(p.conns))
	probes := make([]queue.Probe, 0, len(p.conns))

	for _, conn := range p.conns {
		probed, ok := conn.workers.Connection.Probed()
		if !ok {
			units = append(units, p.fixedUnit(conn, out))

			continue
		}

		probe, err := queue.NewProbe(ctx, p.project, probed)
		if err != nil {
			closeErrs := make([]error, len(probes))
			for slot, opened := range probes {
				closeErrs[slot] = opened.Close()
			}

			return nil, errors.Join(
				fmt.Errorf("read the backlog of %s: %w", probed.Connection().Name(), err),
				errors.Join(closeErrs...),
			)
		}

		probes = append(probes, probe)
		units = append(units, p.probedUnit(conn, probe, out))
	}

	return units, nil
}

func (p queuePlan) fixedUnit(conn connectionPlan, out *queueOutput) queueUnit {
	targets := make([]drainTarget, len(conn.groups))
	runs := make([]func(ctx context.Context) error, len(conn.groups))

	for slot, group := range conn.groups {
		part := conn.partName(group)
		drains := make(chan struct{}, 1)
		fixed := queue.NewFixed(group, conn.workers, queue.Deps{
			Start: p.starter(conn.spec, out.outputs(part)),
			Clock: p.clock,
			Emit:  func(event queue.Event) { out.event(part, event) },
		})

		targets[slot] = drainTarget{name: part, drains: drains}
		runs[slot] = func(ctx context.Context) error {
			return errors.Join(fixed.Run(ctx, drains), fixed.Shutdown(context.WithoutCancel(ctx), p.grace))
		}
	}

	return queueUnit{targets: targets, run: func(ctx context.Context, fail context.CancelFunc) error {
		return runAll(ctx, fail, runs)
	}}
}

func (p queuePlan) probedUnit(conn connectionPlan, probe queue.Probe, out *queueOutput) queueUnit {
	idled := make(chan struct{}, 1)
	runs := make([]*groupRun, len(conn.groups))
	targets := make([]drainTarget, len(conn.groups))

	for i, group := range conn.groups {
		runs[i] = p.groupRun(conn, group, out, idled)
		targets[i] = drainTarget{name: runs[i].part, drains: runs[i].drains}
	}

	poll := newPoller(probe, runs, out, p.clock, idled)

	return queueUnit{targets: targets, run: func(ctx context.Context, fail context.CancelFunc) error {
		scale := make([]func(ctx context.Context) error, 0, len(runs)+1)
		for _, run := range runs {
			scale = append(scale, func(ctx context.Context) error {
				return errors.Join(
					run.scaler.Run(ctx, run.readings, run.drains),
					run.scaler.Shutdown(context.WithoutCancel(ctx), p.grace),
				)
			})
		}

		if wake, ok := p.newWake(conn, poll); ok {
			ended := make(chan error, 1)

			scale = append(scale, func(ctx context.Context) error {
				ended <- wake.Run(ctx)

				return nil
			})

			return errors.Join(runWhile(ctx, fail, scale, func(ctx context.Context) {
				poll.run(ctx, pollFeeds{wakes: wake.Wakes(), ended: ended})
			}), probe.Close())
		}

		return errors.Join(runWhile(ctx, fail, scale, func(ctx context.Context) {
			poll.run(ctx, pollFeeds{wakes: nil, ended: nil})
		}), probe.Close())
	}}
}

// runAll runs every one of runs until ctx ends, calling fail as soon as one
// of them fails.
func runAll(ctx context.Context, fail context.CancelFunc, runs []func(ctx context.Context) error) error {
	return runWhile(ctx, fail, runs, func(ctx context.Context) { <-ctx.Done() })
}

// runWhile runs every one of runs, and lead alongside them, until ctx ends;
// it calls fail as soon as one of runs fails, then waits for all of them.
func runWhile(
	ctx context.Context,
	fail context.CancelFunc,
	runs []func(ctx context.Context) error,
	lead func(ctx context.Context),
) error {
	var running sync.WaitGroup

	errs := make([]error, len(runs))

	for slot, run := range runs {
		running.Go(func() {
			errs[slot] = run(ctx)
			if errs[slot] != nil {
				fail()
			}
		})
	}

	lead(ctx)
	running.Wait()

	return errors.Join(errs...)
}

func (p queuePlan) newWake(conn connectionPlan, poll *poller) (*queue.Wake, bool) {
	if !p.wake {
		return nil, false
	}

	return queue.NewWake(p.project, conn.workers.Connection, queue.QueuesOf(conn.groups), queue.WakeDeps{
		Clock:    p.clock,
		Lost:     poll.wakeLost,
		Claims:   p.claims,
		Released: poll.out.wakeReleased,
	})
}

func newPoller(
	probe queue.Probe,
	runs []*groupRun,
	out *queueOutput,
	clk clock.Clock,
	idled <-chan struct{},
) *poller {
	shortest := slices.MinFunc(runs, func(a, b *groupRun) int { return cmp.Compare(a.group.Poll(), b.group.Poll()) })

	return &poller{
		probe:    probe,
		runs:     runs,
		timeout:  shortest.group.Poll(),
		out:      out,
		clock:    clk,
		idled:    idled,
		probeErr: repeatedError{last: ""},
		wakeErr:  repeatedError{last: ""},
	}
}

func (p queuePlan) starter(spec procgroup.Spec, output Output) func([]string) (queue.Process, error) {
	spec.Stdout = output.ChildStdout()
	spec.Stderr = output.ChildStderr()

	return func(argv []string) (queue.Process, error) {
		spec.Argv = argv

		group, err := p.starts.start(spec)
		if err != nil {
			return nil, err
		}

		return group, nil
	}
}

func (p queuePlan) groupRun(
	conn connectionPlan,
	group queue.Group,
	out *queueOutput,
	idled chan<- struct{},
) *groupRun {
	part := conn.partName(group)
	run := &groupRun{
		group:    group,
		part:     part,
		scaler:   nil,
		readings: make(chan queue.Reading),
		drains:   make(chan struct{}, 1),
		idle:     atomic.Bool{},
		polled:   time.Time{},
		nextDue:  time.Time{},
	}
	run.scaler = queue.NewScaler(group, conn.workers, queue.Deps{
		Start: p.starter(conn.spec, out.outputs(part)),
		Clock: p.clock,
		Emit:  run.emitTo(out, idled),
	})

	return run
}

// dispatch drains the parts a restart names, and every part on a change,
// until ctx ends or watching for changes fails.
func dispatch(ctx context.Context, feed stack.Feed, targets []drainTarget) error {
	changes := feed.Changes

	for {
		select {
		case <-ctx.Done():
			return nil
		case restart := <-feed.Restarts:
			drain(slices.DeleteFunc(slices.Clone(targets), func(target drainTarget) bool {
				return target.name != restart.Name
			}))
			close(restart.Done)
		case batch, ok := <-changes:
			if !ok {
				changes = nil

				continue
			}

			if batch.Err != nil {
				return fmt.Errorf("watch for changes: %w", batch.Err)
			}

			drain(targets)
		}
	}
}

func drain(targets []drainTarget) {
	for _, target := range targets {
		select {
		case target.drains <- struct{}{}:
		default:
		}
	}
}

func (p *poller) run(ctx context.Context, feeds pollFeeds) {
	for ctx.Err() == nil {
		fired, stop := p.clock.Timer(p.earliest(feeds.pacing()).Sub(p.clock.Now()))

		feeds = p.step(ctx, fired, feeds)

		stop()
	}
}

func (f pollFeeds) pacing() pacing {
	if f.wakes != nil {
		return pollStretched
	}

	return pollOnInterval
}

func (p *poller) step(ctx context.Context, fired <-chan time.Time, feeds pollFeeds) pollFeeds {
	pace := feeds.pacing()

	select {
	case <-ctx.Done():
	case <-fired:
		now := p.clock.Now()
		p.poll(ctx, p.selectRuns(func(run *groupRun) bool { return !run.due(pace).After(now) }), pace)
	case queues := <-feeds.wakes:
		p.out.forget(&p.wakeErr)
		p.poll(ctx, p.selectRuns(func(run *groupRun) bool { return run.owns(queues) }), pace)
	case err := <-feeds.ended:
		return p.wakeEnded(feeds, err)
	case <-p.idled:
	}

	return feeds
}

func (p *poller) wakeLost(err error) {
	p.out.reportChanged(&p.wakeErr, fmt.Errorf("%s: %w", wakeLost, err))
}

func (p *poller) wakeEnded(feeds pollFeeds, err error) pollFeeds {
	if err != nil {
		p.out.wakeUnavailable(err)
	}

	feeds.wakes, feeds.ended = nil, nil

	return feeds
}

func (p *poller) earliest(pace pacing) time.Time {
	return slices.MinFunc(p.runs, func(a, b *groupRun) int {
		return a.due(pace).Compare(b.due(pace))
	}).due(pace)
}

func (p *poller) selectRuns(keep func(*groupRun) bool) []*groupRun {
	return slices.DeleteFunc(slices.Clone(p.runs), func(run *groupRun) bool { return !keep(run) })
}

func (p *poller) poll(ctx context.Context, runs []*groupRun, pace pacing) {
	if len(runs) == 0 {
		return
	}

	groups := make([]queue.Group, len(runs))
	for i, run := range runs {
		groups[i] = run.group
	}

	names := queue.QueuesOf(groups)
	now := p.clock.Now()
	probeCtx, cancel := context.WithTimeout(ctx, p.timeout)
	depths, err := p.probe.Depths(probeCtx, names, now)

	cancel()

	if ctx.Err() != nil {
		return
	}

	if err != nil {
		p.out.reportChanged(&p.probeErr, err)
	} else {
		p.out.forget(&p.probeErr)
	}

	byQueue := make(map[string]queue.Depth, len(depths))
	for _, depth := range depths {
		byQueue[depth.Queue] = depth
	}

	for _, run := range runs {
		reading := queue.Reading{Depths: nil, Err: err}
		if err == nil {
			reading.Depths = depthsOf(run.group.Queues(), byQueue)
		}

		run.polledAt(now, pace, reading.Depths)

		select {
		case run.readings <- reading:
		case <-ctx.Done():
			return
		}
	}
}

func depthsOf(names []string, byQueue map[string]queue.Depth) []queue.Depth {
	depths := make([]queue.Depth, len(names))
	for i, name := range names {
		depths[i] = byQueue[name]
	}

	return depths
}
