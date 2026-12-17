package queue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/stubbedev/laraveld/internal/laravel"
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
)

// Scaling is how laraveld runs the workers of a queue connection.
type Scaling string

const (
	// ScalingNone is a connection whose jobs never wait for a worker, so
	// none runs.
	ScalingNone Scaling = "none"
	// ScalingAuto is a connection whose backlog laraveld reads: its workers
	// follow the backlog.
	ScalingAuto Scaling = "autoscaled"
)

// nullConnection is the connection name Laravel's QueueManager resolves to
// the null driver without reading its config.
const nullConnection = string(DriverNull)

var (
	// ErrNoConnection is an app that names no queue connection.
	ErrNoConnection  = errors.New("no queue connection: " + DefaultConnectionKey + " is empty")
	errNotConfigured = errors.New("is not configured")
	errNoProbe       = errors.New("laraveld has no probe for queue driver")
	errNoWorkers     = errors.New("runs no workers")
)

// driverKind is what a queue driver means for laraveld: what resolve adds to
// a resolution for a connection called name with the driver and its config.
type driverKind interface {
	resolve(res *resolution, name string, driver Driver, cfg map[string]any) error
}

// noWorker is a driver whose jobs run without a worker, for the reason why.
type noWorker struct {
	why string
}

// unprobed is a driver laraveld cannot read the backlog of.
type unprobed struct{}

// drivers is every driver laraveld does not treat as unprobed, as
// laravel/framework 12.x's QueueServiceProvider::registerConnectors
// registers them: SyncQueue runs a job as it is pushed, NullQueue drops it,
// DeferredQueue runs it through defer() once the response is sent and
// BackgroundQueue in a PHP process Concurrency's process driver starts after
// the response.
//
//nolint:gochecknoglobals // the driver table every reader of a driver kind looks up
var drivers = map[Driver]driverKind{
	DriverSync:       noWorker{why: "runs each job as it is pushed"},
	DriverNull:       noWorker{why: "discards every job"},
	DriverDeferred:   noWorker{why: "runs each job after the response is sent"},
	DriverBackground: noWorker{why: "runs each job in a background PHP process after the response is sent"},
	DriverRedis: driverSpec{
		open: func(_ context.Context, p *laravel.Project, conn Connection) (Probe, error) {
			return openRedisProbe(p, conn), nil
		},
		defaultMaxTime: 0,
		workerQueues:   allQueues,
		openWake:       openRedisWake,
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
	},
}

//nolint:ireturn // a driver's kind is one of several implementations
func kindOf(driver Driver) driverKind {
	kind, ok := drivers[driver]
	if !ok {
		return unprobed{}
	}

	return kind
}

// NoWorkerDrivers is every driver whose jobs never wait for a worker, sorted.
func NoWorkerDrivers() []Driver {
	var out []Driver

	for driver, kind := range drivers {
		if _, ok := kind.(noWorker); ok {
			out = append(out, driver)
		}
	}

	slices.Sort(out)

	return out
}

// Route is a queue connection a job pushed on the app's connection runs on,
// and how laraveld runs its workers.
type Route struct {
	Connection string  `json:"connection"`
	Driver     Driver  `json:"driver"`
	Scaling    Scaling `json:"scaling"`

	why string
}

// Why says what the route's driver does with a job instead of queuing it
// for a worker; empty when workers run on the route.
func (r Route) Why() string { return r.why }

// Resolved is a queue connection of the app resolved to the connections its
// jobs run on.
type Resolved struct {
	routes  []Route
	workers []Connection
}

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
		reasons[i] = fmt.Sprintf(
			"queue connection %q uses the %s driver, which %s",
			route.Connection,
			route.Driver,
			route.why,
		)
	}

	return strings.Join(reasons, "; ")
}

type resolution struct {
	project *laravel.Project
	out     Resolved
}

// Resolve resolves the app's queue connection called name by its driver.
func Resolve(p *laravel.Project, name string) (Resolved, error) {
	res := &resolution{project: p, out: Resolved{routes: nil, workers: nil}}

	err := res.add(name)
	if err != nil {
		return Resolved{}, err
	}

	return res.out, nil
}

func (res *resolution) add(name string) error {
	driver, cfg, err := connectionOf(res.project, name)
	if err != nil {
		return err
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

func (k noWorker) resolve(res *resolution, name string, driver Driver, _ map[string]any) error {
	res.out.routes = append(res.out.routes, Route{Connection: name, Driver: driver, Scaling: ScalingNone, why: k.why})

	return nil
}

func (unprobed) resolve(_ *resolution, name string, driver Driver, _ map[string]any) error {
	return fmt.Errorf("queue connection %q: %w %q", name, errNoProbe, driver)
}

func (s driverSpec) resolve(res *resolution, name string, driver Driver, cfg map[string]any) error {
	conn, err := newConnection(name, driver, cfg, s)
	if err != nil {
		return err
	}

	res.out.routes = append(res.out.routes, conn.Route())
	res.out.workers = append(res.out.workers, conn)

	return nil
}

// LoadConnection is the app's queue connection called name, which workers
// run on itself.
func LoadConnection(p *laravel.Project, name string) (Connection, error) {
	resolved, err := Resolve(p, name)
	if err != nil {
		return Connection{}, err
	}

	for _, conn := range resolved.workers {
		if conn.name == name {
			return conn, nil
		}
	}

	return Connection{}, fmt.Errorf("queue connection %q %w: %s", name, errNoWorkers, resolved.Idle())
}
