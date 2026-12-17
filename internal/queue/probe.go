// Package queue measures a Laravel queue's backlog straight from its store, the
// way a freshly started worker would see it.
package queue

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
)

// Depth is one queue's backlog at an instant.
type Depth struct {
	Queue string `json:"queue"`
	// Pending can be picked up now: ready jobs, delayed jobs that are due,
	// and jobs whose reservation expired with their worker.
	Pending int64 `json:"pending"`
	// Reserved is being processed right now.
	Reserved int64 `json:"reserved"`
	// Delayed is scheduled for later and not due yet.
	Delayed int64 `json:"delayed"`
	// NextDue is when the first delayed job becomes due; zero when nothing
	// is delayed or the driver cannot tell cheaply, as with the database.
	NextDue time.Time `json:"next_due,omitzero"`
}

// Probe reads queue depths from one queue connection. It is not safe for
// concurrent use.
type Probe interface {
	// Depths returns one Depth per queue, in the order given; a queue with
	// no jobs reads as zeros.
	Depths(ctx context.Context, queues []string, now time.Time) ([]Depth, error)
	Close() error
}

// Driver is a queue driver as config/queue.php names it.
type Driver string

// The queue drivers laraveld tells apart: it probes and runs workers for
// redis and database; sync runs every job inline, so nothing is queued.
const (
	DriverRedis    Driver = "redis"
	DriverDatabase Driver = "database"
	DriverSync     Driver = "sync"
)

// DefaultConnectionKey is the config key of the app's default queue
// connection.
const DefaultConnectionKey = "queue.default"

const (
	connectionEnv  = "QUEUE_CONNECTION"
	connectionsKey = "queue.connections."
	keyDriver      = "driver"
	keyConnection  = "connection"
	keyRetryAfter  = "retry_after"
	keyQueue       = "queue"
	// defaultQueue is the queue Laravel pushes to when a connection names
	// none.
	defaultQueue = "default"
	// defaultRetryAfter is what Laravel's RedisQueue and DatabaseQueue use
	// when the connection sets no retry_after.
	defaultRetryAfter = 60 * time.Second
	// staleAfter is how long a reservation may count as work in flight. A
	// reservation older than that belongs to a worker that was killed, even
	// while a long retry_after keeps it from being retried.
	staleAfter = time.Hour
	// databaseMaxTime recycles database workers, so a worker started with
	// the queues that had jobs then is replaced by one that sees the queues
	// that have jobs now.
	databaseMaxTime = devconfig.Seconds(60 * time.Second)
)

var (
	errUnsupportedDriver = errors.New("unsupported queue driver")
	errRetryAfter        = errors.New("retry_after is not a whole number of seconds")
)

// driverSpec is everything that differs between drivers.
type driverSpec struct {
	open func(ctx context.Context, p *laravel.Project, conn Connection) (Probe, error)
	// defaultMaxTime is queue:work --max-time when a group sets none; zero
	// means no limit.
	defaultMaxTime devconfig.Seconds
	// workerQueues picks the queues a new worker listens on from a group's
	// queues and their depths.
	workerQueues func(queues []string, depths []Depth) []string
	openWake     func(p *laravel.Project, conn Connection, queues []string, deps WakeDeps) *Wake
}

func specOf(driver Driver) (driverSpec, bool) {
	var unsupported driverSpec

	switch driver {
	case DriverRedis:
		return driverSpec{
			open: func(_ context.Context, p *laravel.Project, conn Connection) (Probe, error) {
				return openRedisProbe(p, conn), nil
			},
			defaultMaxTime: 0,
			workerQueues:   allQueues,
			openWake:       openRedisWake,
		}, true
	case DriverDatabase:
		return driverSpec{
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
		}, true
	case DriverSync:
		return unsupported, false
	}

	return unsupported, false
}

// ConnectionName is the app's queue connection: configured when set, such
// as queue.connection of laraveld.yaml, else the app's DefaultConnectionKey,
// else its QUEUE_CONNECTION; empty when none names one.
func ConnectionName(p *laravel.Project, configured string) string {
	return cmp.Or(configured, p.ConfigStringOr(DefaultConnectionKey, p.EnvOr(connectionEnv, "")))
}

// DriverOf is the driver of the app's queue connection called name; empty
// when the app does not configure it.
func DriverOf(p *laravel.Project, name string) Driver {
	return Driver(laravel.ScalarString(connectionConfig(p, name)[keyDriver]))
}

// Queued reports whether a job pushed on the connection called name waits
// for a worker: name is set and its driver is not sync.
func Queued(p *laravel.Project, name string) bool {
	return name != "" && DriverOf(p, name) != DriverSync
}

func connectionConfig(p *laravel.Project, name string) map[string]any {
	return p.ConfigMap(connectionsKey + name)
}

// Connection is a queue connection of the app, as configured under
// queue.connections.<name>, with a supported driver.
type Connection struct {
	name   string
	driver Driver
	queue  string
	config map[string]any
	cut    cutoffs
	spec   driverSpec
}

// LoadConnection reads queue.connections.<name> and checks that laraveld
// supports its driver.
func LoadConnection(p *laravel.Project, name string) (Connection, error) {
	cfg := connectionConfig(p, name)
	driver := Driver(laravel.ScalarString(cfg[keyDriver]))

	spec, ok := specOf(driver)
	if !ok {
		return Connection{}, fmt.Errorf(
			"queue connection %q: %w %q (supported: %s, %s)",
			name, errUnsupportedDriver, driver, DriverRedis, DriverDatabase,
		)
	}

	retryAfter, err := parseRetryAfter(cfg[keyRetryAfter])
	if err != nil {
		return Connection{}, fmt.Errorf("queue connection %q: %w", name, err)
	}

	return Connection{
		name:   name,
		driver: driver,
		queue:  cmp.Or(laravel.ScalarString(cfg[keyQueue]), defaultQueue),
		config: cfg,
		cut:    cutoffs{retryAfter: retryAfter, staleAfter: staleAfter},
		spec:   spec,
	}, nil
}

// Name is the connection's key under queue.connections.
func (c Connection) Name() string { return c.name }

// Driver is the connection's queue driver.
func (c Connection) Driver() Driver { return c.driver }

// Queue is the queue the connection pushes to when a job names none.
func (c Connection) Queue() string { return c.queue }

// NewProbe returns the probe for conn's driver. A redis probe connects lazily,
// on the first Depths call.
//
//nolint:ireturn // the probe is chosen by the connection's driver at run time
func NewProbe(ctx context.Context, p *laravel.Project, conn Connection) (Probe, error) {
	return conn.spec.open(ctx, p, conn)
}

func parseRetryAfter(value any) (time.Duration, error) {
	raw := laravel.ScalarString(value)
	if raw == "" {
		return defaultRetryAfter, nil
	}

	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %q", errRetryAfter, raw)
	}

	return time.Duration(seconds) * time.Second, nil
}

// cutoffs splits reservations by age. A job reserved at or before
// expiredBy(now) has outlived retry_after: a worker would retry it, so it is
// pending. A job reserved after liveAfter(now) is in flight. A reservation in
// between is stale: its worker is presumed dead but the job is not retryable
// yet, so it counts as neither.
type cutoffs struct {
	retryAfter time.Duration
	staleAfter time.Duration
}

func (c cutoffs) expiredBy(now time.Time) int64 {
	return now.Add(-c.retryAfter).Unix()
}

func (c cutoffs) liveAfter(now time.Time) int64 {
	return max(c.expiredBy(now), now.Add(-c.staleAfter).Unix())
}

// depthsInOrder lays counts out in the order queues were asked for, with
// zeros for a queue counts has no entry for.
func depthsInOrder(queues []string, counts map[string]Depth) []Depth {
	out := make([]Depth, len(queues))
	for i, name := range queues {
		depth := counts[name]
		depth.Queue = name
		out[i] = depth
	}

	return out
}
