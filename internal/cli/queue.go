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
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/watch"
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
	grace      time.Duration
	wake       bool
}

type queuePlan struct {
	project *laravel.Project
	groups  []queue.Group
	workers queue.Workers
	spec    procgroup.Spec
	starts  *groupSet
	grace   time.Duration
	wake    bool
	claims  rundir.Claims
	clock   clock.Clock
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
		" on the connection's default queue. A connection whose driver runs no worker (" + noWorkerDrivers() +
		") has nothing to run: the command says why and exits 1.\n" +
		"Every group setting is a flag too (" + flagList(flags.adHoc) + "); any of them defines one ad-hoc group " +
		strconv.Quote(adHocGroup) + " instead, the settings it does not give at their defaults.\n\n" +
		"With the redis driver, a push to a watched queue starts the first worker at once and idle groups read " +
		"their backlog every " + queue.WakeIdlePoll.String() + ", unless --" + noWakeFlag + " or queue.wake is false.\n" +
		"A code change drains every worker (it finishes its current job) unless --" + noWatchFlag + ". " +
		"Workers get " + childMarker + ".\nSIGINT or SIGTERM sends SIGTERM to every worker, waits --" + graceFlag +
		", kills what is left and exits 0."
	cmd.Example = "  " + version.Name + " " + queueName + "\n" +
		"  " + version.Name + " " + queueName + " default mail\n" +
		"  " + version.Name + " " + queueName + " --" + queuesFlag + " default,mail --" + maxFlag + " 3"
	cmd.Args = cobra.ArbitraryArgs
	cmd.RunE = func(cmd *cobra.Command, args []string) error { return flags.run(cmd, env, args) }

	flags.register(cmd.Flags())

	return cmd
}

func noWorkerDrivers() string {
	drivers := queue.NoWorkerDrivers()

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
		flags.Var(flag.Value, flag.name, adHocUsage+flagUsage(flag.Description))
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

	named := []namedGroup{{name: adHocGroup, cfg: f.group}}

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

	conn := resolved.Workers()[0]

	groups := make([]queue.Group, len(req.groups))
	for i, group := range req.groups {
		groups[i], err = queue.NewGroup(group.name, group.cfg, conn)
		if err != nil {
			return queuePlan{}, fmt.Errorf("%s: %w", devconfig.FileName, err)
		}
	}

	command := cfg.Worker
	if command == nil {
		command = laravel.ArtisanCommand(app.php)
	}

	stateHome, err := rundir.StateHome(env.process.getenv)
	if err != nil {
		return queuePlan{}, fmt.Errorf("locate the state directory: %w", err)
	}

	claims, err := rundir.NewClaims(stateHome, os.Getpid())
	if err != nil {
		return queuePlan{}, fmt.Errorf("record keyspace notification claims: %w", err)
	}

	workers := queue.Workers{Command: command, Connection: conn, EnvName: env.EnvName()}
	spec := childSpec(env, app.root, nil, nil)
	spec.Env = workers.Env(spec.Env)

	return queuePlan{
		project: app.project,
		groups:  groups,
		workers: workers,
		spec:    spec,
		starts:  env.process.groups,
		grace:   req.grace,
		wake:    req.wake,
		claims:  claims,
		clock:   env.process.clock,
	}, nil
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
	probe   repeatedError
	wake    repeatedError
}

func newQueueOutput(outputs partOutputs, status Output) *queueOutput {
	return &queueOutput{
		mu:      sync.Mutex{},
		outputs: outputs,
		status:  status,
		err:     nil,
		probe:   repeatedError{last: ""},
		wake:    repeatedError{last: ""},
	}
}

func (o *queueOutput) event(event queue.Event) {
	o.mu.Lock()
	defer o.mu.Unlock()

	name := stack.QueuePartName(event.Group)
	o.err = cmp.Or(o.err, o.outputs(name).Event(groupEvent{Event: event, Name: name}))
}

func (o *queueOutput) probeFailed(err error) { o.reportChanged(&o.probe, err) }

func (o *queueOutput) probeRecovered() { o.forget(&o.probe) }

func (o *queueOutput) wakeLost(err error) {
	o.reportChanged(&o.wake, fmt.Errorf("%s: %w", wakeLost, err))
}

func (o *queueOutput) wakeRecovered() { o.forget(&o.wake) }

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
	scaler   *queue.Scaler
	readings chan queue.Reading
	drains   chan struct{}
	idle     atomic.Bool
	polled   time.Time
	nextDue  time.Time
}

func (r *groupRun) emitTo(out *queueOutput, idled chan<- struct{}) func(queue.Event) {
	return func(event queue.Event) {
		out.event(event)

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

func (r *groupRun) partName() string {
	return stack.QueuePartName(r.group.Name())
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
	changes  <-chan watch.Batch
	restarts <-chan stack.Restart
	wakes    <-chan []string
	ended    <-chan error
}

type poller struct {
	probe   queue.Probe
	runs    []*groupRun
	timeout time.Duration
	out     *queueOutput
	clock   clock.Clock
	idled   <-chan struct{}
}

func (p queuePlan) part() plannedPart {
	parts := make([]rundir.Part, len(p.groups))
	for i, group := range p.groups {
		parts[i] = rundir.Starting(stack.QueuePartName(group.Name()))
	}

	return plannedPart{parts: parts, run: p.run}
}

func (p queuePlan) run(ctx context.Context, outputs partOutputs, feed stack.Feed) error {
	probe, err := queue.NewProbe(ctx, p.project, p.workers.Connection)
	if err != nil {
		return fmt.Errorf("read the backlog of %s: %w", p.workers.Connection.Name(), err)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	out := newQueueOutput(outputs, outputs(stack.QueuePartName(p.groups[0].Name())))
	idled := make(chan struct{}, 1)
	runs := p.groupRuns(out, idled)
	errs := make([]error, len(runs))
	feeds := pollFeeds{changes: feed.Changes, restarts: feed.Restarts, wakes: nil, ended: nil}

	var running sync.WaitGroup

	for slot, run := range runs {
		running.Go(func() {
			errs[slot] = errors.Join(
				run.scaler.Run(ctx, run.readings, run.drains),
				run.scaler.Shutdown(context.WithoutCancel(ctx), p.grace),
			)
			if errs[slot] != nil {
				cancel()
			}
		})
	}

	if wake, ok := p.newWake(out); ok {
		ended := make(chan error, 1)
		feeds.wakes, feeds.ended = wake.Wakes(), ended

		running.Go(func() { ended <- wake.Run(ctx) })
	}

	pollErr := p.poller(probe, runs, out, idled).run(ctx, feeds)

	cancel()
	running.Wait()

	stopErrs := make([]error, len(runs))
	for i, run := range runs {
		stopErrs[i] = outputs(run.partName()).Event(partEvent(p.clock, supervise.Stopped, run.partName()))
	}

	return errors.Join(pollErr, errors.Join(errs...), out.err, errors.Join(stopErrs...), probe.Close())
}

func (p queuePlan) newWake(out *queueOutput) (*queue.Wake, bool) {
	if !p.wake {
		return nil, false
	}

	return queue.NewWake(p.project, p.workers.Connection, queue.QueuesOf(p.groups),
		queue.WakeDeps{Clock: p.clock, Lost: out.wakeLost, Claims: p.claims, Released: out.wakeReleased})
}

func (p queuePlan) poller(probe queue.Probe, runs []*groupRun, out *queueOutput, idled <-chan struct{}) *poller {
	shortest := slices.MinFunc(p.groups, func(a, b queue.Group) int { return cmp.Compare(a.Poll(), b.Poll()) })

	return &poller{probe: probe, runs: runs, timeout: shortest.Poll(), out: out, clock: p.clock, idled: idled}
}

func (p queuePlan) starter(spec procgroup.Spec) func([]string) (queue.Process, error) {
	return func(argv []string) (queue.Process, error) {
		spec.Argv = argv

		group, err := p.starts.start(spec)
		if err != nil {
			return nil, err
		}

		return group, nil
	}
}

func (p queuePlan) groupRuns(out *queueOutput, idled chan<- struct{}) []*groupRun {
	runs := make([]*groupRun, 0, len(p.groups))
	for _, group := range p.groups {
		runs = append(runs, p.groupRun(group, out, idled))
	}

	return runs
}

func (p queuePlan) groupRun(group queue.Group, out *queueOutput, idled chan<- struct{}) *groupRun {
	output := out.outputs(stack.QueuePartName(group.Name()))
	spec := p.spec
	spec.Stdout = output.ChildStdout()
	spec.Stderr = output.ChildStderr()

	run := &groupRun{
		group:    group,
		scaler:   nil,
		readings: make(chan queue.Reading),
		drains:   make(chan struct{}, 1),
		idle:     atomic.Bool{},
		polled:   time.Time{},
		nextDue:  time.Time{},
	}
	run.scaler = queue.NewScaler(group, p.workers, queue.Deps{
		Start: p.starter(spec),
		Now:   p.clock.Now,
		Emit:  run.emitTo(out, idled),
	})

	return run
}

func (p *poller) run(ctx context.Context, feeds pollFeeds) error {
	for {
		fired, stop := p.clock.Timer(p.earliest(feeds.pacing()).Sub(p.clock.Now()))

		next, err := p.step(ctx, fired, feeds)

		stop()

		if err != nil || ctx.Err() != nil {
			return err
		}

		feeds = next
	}
}

func (f pollFeeds) pacing() pacing {
	if f.wakes != nil {
		return pollStretched
	}

	return pollOnInterval
}

func (p *poller) step(ctx context.Context, fired <-chan time.Time, feeds pollFeeds) (pollFeeds, error) {
	pace := feeds.pacing()

	select {
	case <-ctx.Done():
	case <-fired:
		now := p.clock.Now()
		p.poll(ctx, p.selectRuns(func(run *groupRun) bool { return !run.due(pace).After(now) }), pace)
	case queues := <-feeds.wakes:
		p.out.wakeRecovered()
		p.poll(ctx, p.selectRuns(func(run *groupRun) bool { return run.owns(queues) }), pace)
	case err := <-feeds.ended:
		return p.wakeEnded(feeds, err), nil
	case <-p.idled:
	case restart := <-feeds.restarts:
		drain(p.selectRuns(func(run *groupRun) bool { return run.partName() == restart.Name }))
		close(restart.Done)
	case batch, ok := <-feeds.changes:
		if !ok {
			feeds.changes = nil

			return feeds, nil
		}

		return feeds, p.changed(batch)
	}

	return feeds, nil
}

func (p *poller) wakeEnded(feeds pollFeeds, err error) pollFeeds {
	if err != nil {
		p.out.wakeUnavailable(err)
	}

	feeds.wakes, feeds.ended = nil, nil

	return feeds
}

func (p *poller) changed(batch watch.Batch) error {
	if batch.Err != nil {
		return fmt.Errorf("watch for changes: %w", batch.Err)
	}

	drain(p.runs)

	return nil
}

func (p *poller) earliest(pace pacing) time.Time {
	return slices.MinFunc(p.runs, func(a, b *groupRun) int {
		return a.due(pace).Compare(b.due(pace))
	}).due(pace)
}

func (p *poller) selectRuns(keep func(*groupRun) bool) []*groupRun {
	return slices.DeleteFunc(slices.Clone(p.runs), func(run *groupRun) bool { return !keep(run) })
}

func drain(runs []*groupRun) {
	for _, run := range runs {
		select {
		case run.drains <- struct{}{}:
		default:
		}
	}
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
		p.out.probeFailed(err)
	} else {
		p.out.probeRecovered()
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
