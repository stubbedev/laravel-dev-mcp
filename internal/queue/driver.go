package queue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/queue/scaling"
)

// Driver is a queue driver as config/queue.php names it.
type Driver string

// The queue drivers of laravel/framework that laraveld treats apart from a
// driver it has no probe for.
const (
	DriverRedis      Driver = "redis"
	DriverDatabase   Driver = "database"
	DriverSync       Driver = "sync"
	DriverNull       Driver = "null"
	DriverDeferred   Driver = "deferred"
	DriverBackground Driver = "background"
	DriverFailover   Driver = "failover"
	DriverBeanstalkd Driver = "beanstalkd"
	DriverSQS        Driver = "sqs"
)

// nullConnection is the connection name Laravel's QueueManager resolves to
// the null driver without reading its config.
const nullConnection = string(DriverNull)

// keyConnections is the connections a failover connection lists, in the
// order it tries them.
const keyConnections = "connections"

var (
	// ErrNoConnection is an app that names no queue connection.
	ErrNoConnection  = errors.New("no queue connection: " + DefaultConnectionKey + " is empty")
	errNotConfigured = errors.New("is not configured")
	errFailoverLoop  = errors.New("failover connections loop")
	errFailoverList  = errors.New("must list queue connections")
)

// driverKind is what a queue driver means for laraveld: what resolve adds to
// a resolution for a connection called name with the driver and its config.
type driverKind interface {
	resolve(res *resolution, name string, driver Driver, cfg map[string]any) error
	// mode is how the driver's connections run their workers; false for a
	// driver whose connections stand for others.
	mode() (scaling.Mode, bool)
}

// noWorker is a driver whose jobs run without a worker, for the reason why.
type noWorker struct {
	why string
}

// fixedWorkers is the spec of every driver laraveld has no probe for, such as
// a package's driver: workers listen on every queue of their group and are
// never recycled.
//
//nolint:gochecknoglobals // the kind of every driver the table does not name
var fixedWorkers = driverSpec{
	open:           nil,
	defaultMaxTime: 0,
	workerQueues:   allQueues,
	openWake:       nil,
	why:            "has no probe in laraveld: each group runs its min workers, at least one, without autoscaling or wake",
}

// failover is a driver whose connection pushes each job to the first of its
// connections that takes it, as laravel/framework 12.x's FailoverQueue
// does, and pops only from the first: queue:work on it would leave the jobs
// on every other connection waiting. Its jobs therefore run on each of its
// connections, resolved by their own drivers.
type failover struct{}

// drivers is every driver laraveld treats apart from fixedWorkers, as
// laravel/framework 12.x's QueueServiceProvider::registerConnectors
// registers them: SyncQueue runs a job as it is pushed, NullQueue drops it,
// DeferredQueue runs it through defer() once the response is sent and
// BackgroundQueue in a PHP process Concurrency's process driver starts after
// the response; FailoverQueue stands for the connections it lists.
//
//nolint:gochecknoglobals // the driver table every reader of a driver kind looks up
var drivers = map[Driver]driverKind{
	DriverSync:       noWorker{why: "runs each job as it is pushed"},
	DriverNull:       noWorker{why: "discards every job"},
	DriverDeferred:   noWorker{why: "runs each job after the response is sent"},
	DriverBackground: noWorker{why: "runs each job in a background PHP process after the response is sent"},
	DriverFailover:   failover{},
	DriverRedis: driverSpec{
		open: func(_ context.Context, p *laravel.Project, conn Connection) (Probe, error) {
			return openRedisProbe(p, conn), nil
		},
		defaultMaxTime: 0,
		workerQueues:   allQueues,
		openWake:       openRedisWake,
		why:            "",
	},
	DriverDatabase: driverSpec{
		open: func(ctx context.Context, p *laravel.Project, conn Connection) (Probe, error) {
			probe, err := openDatabaseProbe(ctx, p, conn)
			if err != nil {
				return nil, err
			}

			return probe, nil
		},
		defaultMaxTime: databaseMaxTime,
		workerQueues:   pendingQueues,
		openWake:       nil,
		why:            "",
	},
	DriverBeanstalkd: driverSpec{
		open: func(_ context.Context, _ *laravel.Project, conn Connection) (Probe, error) {
			probe, err := openBeanstalkdProbe(conn)
			if err != nil {
				return nil, err
			}

			return probe, nil
		},
		defaultMaxTime: 0,
		workerQueues:   allQueues,
		openWake:       nil,
		why:            "",
	},
	DriverSQS: driverSpec{
		open: func(ctx context.Context, p *laravel.Project, conn Connection) (Probe, error) {
			probe, err := openSQSProbe(ctx, p, conn)
			if err != nil {
				return nil, err
			}

			return probe, nil
		},
		defaultMaxTime: 0,
		workerQueues:   allQueues,
		openWake:       nil,
		why:            "",
	},
}

//nolint:ireturn // a driver's kind is one of several implementations
func kindOf(driver Driver) driverKind {
	kind, ok := drivers[driver]
	if !ok {
		return fixedWorkers
	}

	return kind
}

// DriversWith is every driver the table names whose connections run their
// workers as mode says, sorted.
func DriversWith(mode scaling.Mode) []Driver {
	var out []Driver

	for driver, kind := range drivers {
		if kindMode, ok := kind.mode(); ok && kindMode == mode {
			out = append(out, driver)
		}
	}

	slices.Sort(out)

	return out
}

// Route is a queue connection a job pushed on the app's connection runs on,
// and how laraveld runs its workers.
type Route struct {
	Connection string       `json:"connection"`
	Driver     Driver       `json:"driver"`
	Scaling    scaling.Mode `json:"scaling"`

	why    string
	probed *Probed
}

// Note says, for a route laraveld reads no backlog of, which driver its
// connection uses and what that driver does; empty otherwise.
func (r Route) Note() string {
	if r.why == "" {
		return ""
	}

	return fmt.Sprintf("queue connection %q uses the %s driver, which %s", r.Connection, r.Driver, r.why)
}

// Probed is the route's connection when laraveld reads its backlog.
func (r Route) Probed() (Probed, bool) {
	if r.probed == nil {
		var none Probed

		return none, false
	}

	return *r.probed, true
}

// Resolved is a queue connection of the app resolved to the connections its
// jobs run on.
type Resolved struct {
	name     string
	driver   Driver
	routes   []Route
	workers  []Connection
	expanded bool
}

// Name is the resolved connection's name.
func (r Resolved) Name() string { return r.name }

// Driver is the resolved connection's driver.
func (r Resolved) Driver() Driver { return r.driver }

// Expanded says whether the resolved connection stands for others, as a
// failover connection does; its Routes are then those others.
func (r Resolved) Expanded() bool { return r.expanded }

// Routes is every connection the resolved connection's jobs run on.
func (r Resolved) Routes() []Route { return r.routes }

// Workers is the connections workers run on.
func (r Resolved) Workers() []Connection { return r.workers }

// Idle says why no worker runs for the resolved connection, or "" when one
// does.
func (r Resolved) Idle() string {
	if len(r.workers) > 0 {
		return ""
	}

	reasons := make([]string, len(r.routes))
	for i, route := range r.routes {
		reasons[i] = route.Note()
	}

	return strings.Join(reasons, "; ")
}

type resolution struct {
	project *laravel.Project
	out     Resolved
	// via is the failover connections being resolved, outermost first.
	via []string
}

// Resolve resolves the app's queue connection called name by its driver:
// itself, or the connections a failover connection lists, each once.
func Resolve(p *laravel.Project, name string) (Resolved, error) {
	res := &resolution{
		project: p,
		out:     Resolved{name: name, driver: "", routes: nil, workers: nil, expanded: false},
		via:     nil,
	}

	err := res.add(name)
	if err != nil {
		return Resolved{}, err
	}

	return res.out, nil
}

func (res *resolution) add(name string) error {
	if slices.Contains(res.via, name) {
		return fmt.Errorf("%w: %s", errFailoverLoop, strings.Join(append(slices.Clone(res.via), name), " -> "))
	}

	if slices.ContainsFunc(res.out.routes, func(route Route) bool { return route.Connection == name }) {
		return nil
	}

	driver, cfg, err := connectionOf(res.project, name)
	if len(res.via) > 0 && errors.Is(err, errNotConfigured) {
		return fmt.Errorf("%w (Laravel would skip it silently when pushing a job)", err)
	}

	if err != nil {
		return err
	}

	if len(res.via) == 0 {
		res.out.driver = driver
	}

	return kindOf(driver).resolve(res, name, driver, cfg)
}

// connectionOf is the driver and config of the connection called name, as
// QueueManager::getConfig reads them.
func connectionOf(project *laravel.Project, name string) (Driver, map[string]any, error) {
	switch name {
	case "":
		return "", nil, ErrNoConnection
	case nullConnection:
		return DriverNull, map[string]any{}, nil
	}

	cfg := connectionConfig(project, name)

	driver := Driver(laravel.ScalarString(cfg[laravel.DriverKey]))
	if driver == "" {
		return "", nil, fmt.Errorf("queue connection %q %w: %s%s.%s is not set",
			name, errNotConfigured, connectionsKey, name, laravel.DriverKey)
	}

	return driver, cfg, nil
}

func (noWorker) mode() (scaling.Mode, bool) { return scaling.None, true }

func (k noWorker) resolve(res *resolution, name string, driver Driver, _ map[string]any) error {
	res.out.routes = append(
		res.out.routes,
		Route{Connection: name, Driver: driver, Scaling: scaling.None, why: k.why, probed: nil},
	)

	return nil
}

func (s driverSpec) mode() (scaling.Mode, bool) { return s.scaling(), true }

func (s driverSpec) resolve(res *resolution, name string, driver Driver, cfg map[string]any) error {
	conn, err := newConnection(name, driver, cfg, s)
	if err != nil {
		return err
	}

	res.out.routes = append(res.out.routes, conn.Route())
	res.out.workers = append(res.out.workers, conn)

	return nil
}

func (failover) mode() (scaling.Mode, bool) { return "", false }

func (failover) resolve(res *resolution, name string, _ Driver, cfg map[string]any) error {
	names, err := failoverConnections(cfg[keyConnections])
	if err != nil {
		return fmt.Errorf("failover queue connection %q: %s%s.%s %w", name, connectionsKey, name, keyConnections, err)
	}

	res.out.expanded = true
	res.via = append(res.via, name)

	for _, listed := range names {
		err := res.add(listed)
		if err != nil {
			return fmt.Errorf("failover queue connection %q: %w", name, err)
		}
	}

	res.via = res.via[:len(res.via)-1]

	return nil
}

// failoverConnections is the names a failover connection's connections
// lists, in order.
func failoverConnections(value any) ([]string, error) {
	listed, ok := value.([]any)
	if !ok || len(listed) == 0 {
		return nil, errFailoverList
	}

	names := make([]string, len(listed))
	for i, entry := range listed {
		names[i] = laravel.ScalarString(entry)
		if names[i] == "" {
			return nil, errFailoverList
		}
	}

	return names, nil
}
