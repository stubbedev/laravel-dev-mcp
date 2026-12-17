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
	"github.com/stubbedev/laraveld/internal/queue/scaling"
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

// DefaultConnectionKey is the config key of the app's default queue
// connection.
const DefaultConnectionKey = "queue.default"

const (
	connectionEnv  = "QUEUE_CONNECTION"
	connectionsKey = "queue.connections."
	keyRetryAfter  = "retry_after"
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

var errRetryAfter = errors.New("retry_after is not a whole number of seconds")

// driverSpec is how laraveld runs and probes the workers of a driver whose
// jobs wait for one.
type driverSpec struct {
	// open opens the driver's probe; nil when laraveld has none, and the
	// connection's workers are fixed.
	open func(ctx context.Context, p *laravel.Project, conn Connection) (Probe, error)
	// defaultMaxTime is queue:work --max-time when a group sets none; zero
	// means no limit.
	defaultMaxTime devconfig.Seconds
	// workerQueues picks the queues a new worker listens on from a group's
	// queues and their depths.
	workerQueues func(queues []string, depths []Depth) []string
	openWake     func(p *laravel.Project, conn Connection, queues []string, deps WakeDeps) *Wake
	// why says how workers run without a probe; empty with one.
	why string
}

func (s driverSpec) scaling() scaling.Mode {
	if s.open == nil {
		return scaling.Fixed
	}

	return scaling.Auto
}

// ConnectionName is the app's queue connection: configured when set, such
// as queue.connection of laraveld.yaml, else the app's DefaultConnectionKey,
// else its QUEUE_CONNECTION; empty when none names one.
func ConnectionName(p *laravel.Project, configured string) string {
	return cmp.Or(configured, p.ConfigStringOr(DefaultConnectionKey, p.EnvOr(connectionEnv, "")))
}

func connectionConfig(p *laravel.Project, name string) map[string]any {
	return p.ConfigMap(connectionsKey + name)
}

// Connection is a queue connection of the app, as configured under
// queue.connections.<name>, that workers run on.
type Connection struct {
	name   string
	driver Driver
	queue  string
	config map[string]any
	cut    cutoffs
	spec   driverSpec
}

func newConnection(name string, driver Driver, cfg map[string]any, spec driverSpec) (Connection, error) {
	retryAfter, err := parseRetryAfter(cfg[keyRetryAfter])
	if err != nil {
		return Connection{}, fmt.Errorf("queue connection %q: %w", name, err)
	}

	return Connection{
		name:   name,
		driver: driver,
		queue:  cmp.Or(laravel.ScalarString(cfg[laravel.QueueKey]), defaultQueue),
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

// Route is the connection as a route of jobs.
func (c Connection) Route() Route {
	route := Route{Connection: c.name, Driver: c.driver, Scaling: c.spec.scaling(), why: c.spec.why, probed: nil}

	if probed, ok := c.Probed(); ok {
		route.probed = &probed
	}

	return route
}

// Probed is a connection laraveld reads the backlog of; Connection.Probed is
// the only way to one, so nothing probes a connection with fixed workers.
type Probed struct {
	conn Connection
}

// Probed is c as a connection laraveld reads the backlog of, or false when
// laraveld has no probe for its driver.
func (c Connection) Probed() (Probed, bool) {
	return Probed{conn: c}, c.spec.open != nil
}

// Connection is the probed connection.
func (p Probed) Connection() Connection { return p.conn }

// NewProbe returns the probe for conn's driver. A redis probe connects lazily,
// on the first Depths call.
//
//nolint:ireturn // the probe is chosen by the connection's driver at run time
func NewProbe(ctx context.Context, p *laravel.Project, conn Probed) (Probe, error) {
	return conn.conn.spec.open(ctx, p, conn.conn)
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
