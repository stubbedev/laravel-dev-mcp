package queue

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/dbconn"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/queue/scaling"
	"github.com/stubbedev/laraveld/internal/resp"
	"github.com/stubbedev/laraveld/internal/resp/resptest"
)

const (
	testNow          = 1_800_000_000
	shortRetryAfter  = 90
	longRetryAfter   = 7200
	testRedisPrefix  = "app_"
	testQueue        = "default"
	testHashTagged   = "{emails}"
	testEmptyQueue   = "empty"
	testOtherQueue   = "other"
	testRedisConn    = "redis"
	testDatabaseConn = "database"
	testUnprobed     = Driver("sqs")
	testFailover     = string(DriverFailover)
	testHighQueue    = "high"
	jobsQueueIndex   = "jobs_queue_index"
	createJobsTable  = `CREATE TABLE "jobs" ("id" integer primary key autoincrement not null, ` +
		`"queue" varchar not null, "payload" text not null, "attempts" integer not null, "reserved_at" integer, ` +
		`"available_at" integer not null, "created_at" integer not null)`
	createJobsIndex   = `CREATE INDEX "` + jobsQueueIndex + `" on "jobs" ("queue")`
	sqliteScanPrefix  = "SCAN "
	sqliteUsingIndex  = "USING INDEX " + jobsQueueIndex
	phpConfigOpenTag  = "<?php return "
	phpConfigCloseTag = ";"
)

func testTime() time.Time { return time.Unix(testNow, 0) }

func at(offset int) float64 { return float64(testNow + offset) }

func newProject(t *testing.T, queueConfig, databaseConfig string) *laravel.Project {
	t.Helper()

	return laraveltest.Project(t, laraveltest.Files{
		"config/queue.php":    phpConfigOpenTag + queueConfig + phpConfigCloseTag,
		"config/database.php": phpConfigOpenTag + databaseConfig + phpConfigCloseTag,
	})
}

func redisProject(t *testing.T, srv *resptest.Server, retryAfter string) *laravel.Project {
	t.Helper()

	return redisProjectOn(
		t,
		resp.Target{Addr: srv.Addr(), Username: "", Password: "", DB: 0},
		testRedisPrefix,
		retryAfter,
	)
}

func redisProjectOn(t *testing.T, target resp.Target, prefix, retryAfter string) *laravel.Project {
	t.Helper()

	host, port, err := net.SplitHostPort(target.Addr)
	if err != nil {
		t.Fatalf("redis address %q: %v", target.Addr, err)
	}

	return newProject(
		t,
		`['connections' => ['redis' => ['driver' => 'redis', 'connection' => 'default', 'retry_after' => `+retryAfter+`]]]`,
		`['redis' => ['options' => ['prefix' => '`+prefix+`'], `+
			`'default' => ['host' => '`+host+`', 'port' => '`+port+`', 'username' => '`+target.Username+
			`', 'password' => '`+target.Password+`', 'database' => '`+strconv.Itoa(target.DB)+`']]]`,
	)
}

//nolint:ireturn // the probe of the connection's driver, as NewProbe returns it
func newTestProbe(t *testing.T, project *laravel.Project, connection string) Probe {
	t.Helper()

	conn, err := LoadConnection(project, connection)
	if err != nil {
		t.Fatalf("LoadConnection(%s): %v", connection, err)
	}

	probed, ok := conn.Probed()
	if !ok {
		t.Fatalf("connection %s is not probed", connection)
	}

	probe, err := NewProbe(t.Context(), project, probed)
	if err != nil {
		t.Fatalf("NewProbe(%s): %v", connection, err)
	}

	t.Cleanup(func() { _ = probe.Close() })

	return probe
}

func wantDepths(t *testing.T, probe Probe, queues []string, want []Depth) {
	t.Helper()

	got, err := probe.Depths(t.Context(), queues, testTime())
	if err != nil {
		t.Fatalf("Depths(%v): %v", queues, err)
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("Depths(%v) =\n%+v\nwant\n%+v", queues, got, want)
	}
}

func redisList(queue string) string { return testRedisPrefix + redisQueueKeyPrefix + queue }

func TestRedisDepthsSortsEveryKindOfEntry(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	list := redisList(testQueue)
	srv.RPush(list, "ready-1", "ready-2")
	srv.ZAdd(list+redisDelayedSuffix, at(-5), "due")
	srv.ZAdd(list+redisDelayedSuffix, at(0), "due-now")
	srv.ZAdd(list+redisDelayedSuffix, at(60), "future")
	srv.ZAdd(list+redisReservedSuffix, at(30), "in-flight")
	srv.ZAdd(list+redisReservedSuffix, at(0), "expired-now")
	srv.ZAdd(list+redisReservedSuffix, at(-1), "expired")
	srv.RPush(redisList(testHashTagged), "tagged")
	srv.RPush(testQueue, "unprefixed-is-not-ours")

	probe := newTestProbe(t, redisProject(t, srv, "90"), testRedisConn)

	wantDepths(t, probe, []string{testEmptyQueue, testQueue, testHashTagged}, []Depth{
		{Queue: testEmptyQueue, Pending: 0, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
		{Queue: testQueue, Pending: 6, Reserved: 1, Delayed: 1, NextDue: testTime().Add(time.Minute).UTC()},
		{Queue: testHashTagged, Pending: 1, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
	})

	if got := srv.RoundTrips(); got != 1 {
		t.Errorf("round trips for three queues = %d, want 1", got)
	}
}

func TestRedisNextDueIsTheEarliestJobNotDueYet(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	delayed := redisList(testQueue) + redisDelayedSuffix
	srv.ZAdd(delayed, at(-30), "overdue")
	srv.ZAdd(delayed, at(600), "later")
	srv.ZAdd(delayed, at(2), "in-two-seconds")

	probe := newTestProbe(t, redisProject(t, srv, "90"), testRedisConn)

	wantDepths(t, probe, []string{testQueue, testEmptyQueue}, []Depth{
		{Queue: testQueue, Pending: 1, Reserved: 0, Delayed: 2, NextDue: testTime().Add(2 * time.Second).UTC()},
		{Queue: testEmptyQueue, Pending: 0, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
	})

	if got := srv.RoundTrips(); got != 1 {
		t.Errorf("round trips = %d, want 1", got)
	}
}

func TestRedisStaleReservationIsNeitherPendingNorReserved(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	reserved := redisList(testQueue) + redisReservedSuffix
	srv.ZAdd(reserved, at(-60+longRetryAfter), "reserved-a-minute-ago")
	srv.ZAdd(reserved, at(-5400+longRetryAfter), "reserved-90-minutes-ago")
	srv.ZAdd(reserved, at(-longRetryAfter+longRetryAfter), "reserved-retry-after-ago")

	probe := newTestProbe(t, redisProject(t, srv, "7200"), testRedisConn)

	wantDepths(
		t,
		probe,
		[]string{testQueue},
		[]Depth{{Queue: testQueue, Pending: 1, Reserved: 1, Delayed: 0, NextDue: time.Time{}}},
	)
}

func TestRedisProbeKeepsItsConnectionAndReconnectsOnce(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.RPush(redisList(testQueue), "a")

	probe := newTestProbe(t, redisProject(t, srv, "90"), testRedisConn)

	wantDepths(
		t,
		probe,
		[]string{testQueue},
		[]Depth{{Queue: testQueue, Pending: 1, Reserved: 0, Delayed: 0, NextDue: time.Time{}}},
	)
	wantDepths(
		t,
		probe,
		[]string{testQueue},
		[]Depth{{Queue: testQueue, Pending: 1, Reserved: 0, Delayed: 0, NextDue: time.Time{}}},
	)

	srv.DropConnections()
	srv.RPush(redisList(testQueue), "b")

	wantDepths(
		t,
		probe,
		[]string{testQueue},
		[]Depth{{Queue: testQueue, Pending: 2, Reserved: 0, Delayed: 0, NextDue: time.Time{}}},
	)

	if got := srv.RoundTrips(); got != 3 {
		t.Errorf("round trips = %d, want 3", got)
	}
}

func TestConnectionNameKeepsAnEmptyQueueDefault(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		queueConfig string
		want        string
	}{
		"empty queue.default":  {queueConfig: `['default' => '']`, want: ""},
		"unset queue.default":  {queueConfig: `[]`, want: string(DriverRedis)},
		"queue.default is set": {queueConfig: `['default' => 'database']`, want: string(DriverDatabase)},
	}

	for name, test := range cases {
		p := laraveltest.Project(t, laraveltest.Files{
			"config/queue.php": phpConfigOpenTag + test.queueConfig + phpConfigCloseTag,
			laravel.DotEnv:     connectionEnv + "=" + string(DriverRedis) + "\n",
		})

		if got := ConnectionName(p, ""); got != test.want {
			t.Errorf("%s: ConnectionName = %q, want %q", name, got, test.want)
		}
	}
}

func TestResolveClassifiesTheFrameworkDrivers(t *testing.T) {
	t.Parallel()

	cases := map[Driver]scaling.Mode{
		DriverSync:       scaling.None,
		DriverNull:       scaling.None,
		DriverDeferred:   scaling.None,
		DriverBackground: scaling.None,
		DriverRedis:      scaling.Auto,
		DriverDatabase:   scaling.Auto,
		testUnprobed:     scaling.Fixed,
	}

	for driver, want := range cases {
		wantResolved(t, driver, want)
	}
}

func wantResolved(t *testing.T, driver Driver, want scaling.Mode) {
	t.Helper()

	name := "app-" + string(driver)
	p := newProject(t, `['connections' => ['`+name+`' => ['driver' => '`+string(driver)+`']]]`, `[]`)

	resolved, err := Resolve(p, name)
	if err != nil {
		t.Fatalf("Resolve(%s): %v", name, err)
	}

	if got := resolved.Routes(); len(got) != 1 || got[0].Connection != name || got[0].Driver != driver ||
		got[0].Scaling != want {
		t.Errorf("Resolve(%s).Routes() = %+v, want one %s route", name, got, want)
	}

	wantIdle(t, resolved, driver, want)
}

func wantIdle(t *testing.T, resolved Resolved, driver Driver, mode scaling.Mode) {
	t.Helper()

	runs := mode != scaling.None

	if got := len(resolved.Workers()) == 1; got != runs {
		t.Errorf("%s runs workers = %v, want %v", driver, got, runs)
	}

	idle := resolved.Idle()
	if runs && idle != "" || !runs && !strings.Contains(idle, string(driver)) {
		t.Errorf("%s: Idle() = %q, want the driver named exactly when no worker runs", driver, idle)
	}
}

func TestResolveReadsTheNullConnectionWithoutConfig(t *testing.T) {
	t.Parallel()

	resolved, err := Resolve(newProject(t, `[]`, `[]`), nullConnection)
	if err != nil {
		t.Fatal(err)
	}

	if routes := resolved.Routes(); len(routes) != 1 || routes[0].Driver != DriverNull || len(resolved.Workers()) != 0 {
		t.Fatalf("Resolve(null) = %+v, want the null driver and no workers", resolved)
	}
}

func TestResolveRejectsAnUnconfiguredConnection(t *testing.T) {
	t.Parallel()

	_, err := Resolve(newProject(t, `['connections' => []]`, `[]`), testRedisConn)
	if !errors.Is(err, errNotConfigured) || !strings.Contains(err.Error(), connectionsKey+testRedisConn) {
		t.Fatalf("Resolve(unconfigured) = %v, want errNotConfigured naming the missing key", err)
	}
}

func TestLoadConnectionRejectsAConnectionWithoutWorkers(t *testing.T) {
	t.Parallel()

	p := newProject(t, `['connections' => ['inline' => ['driver' => 'sync']]]`, `[]`)

	_, err := LoadConnection(p, "inline")
	if !errors.Is(err, errNoWorkers) || !strings.Contains(err.Error(), string(DriverSync)) {
		t.Fatalf("LoadConnection(inline) = %v, want errNoWorkers naming the sync driver", err)
	}
}

func TestResolveRunsFixedWorkersOnADriverWithoutAProbe(t *testing.T) {
	t.Parallel()

	for _, driver := range []Driver{testUnprobed, "beanstalkd", "rabbitmq"} {
		wantResolved(t, driver, scaling.Fixed)

		project := newProject(t, `['connections' => ['jobs' => ['driver' => '`+string(driver)+`']]]`, `[]`)

		conn, err := LoadConnection(project, "jobs")
		if err != nil {
			t.Fatalf("LoadConnection(%s): %v", driver, err)
		}

		if _, probed := conn.Probed(); probed {
			t.Errorf("%s connection is probed, want fixed workers", driver)
		}

		var deps WakeDeps

		if _, woken := NewWake(project, conn, []string{testQueue}, deps); woken {
			t.Errorf("%s connection has a wake, want none", driver)
		}
	}
}

type job struct {
	queue       string
	reservedAt  any
	availableAt int
}

func sqliteJobs(t *testing.T, jobs ...job) (string, *sql.DB) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "database.sqlite")

	jobsDB, err := sql.Open(string(dbconn.SQLite), path)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = jobsDB.Close() })

	for _, stmt := range []string{createJobsTable, createJobsIndex} {
		_, err = jobsDB.ExecContext(t.Context(), stmt)
		if err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	insertJobs(t, jobsDB, dbconn.SQLite, jobs)

	return path, jobsDB
}

func databaseProject(t *testing.T, path, retryAfter string) *laravel.Project {
	t.Helper()

	return newProject(
		t,
		`['connections' => ['database' => ['driver' => 'database', 'connection' => 'sqlite', 'table' => 'jobs', `+
			`'retry_after' => `+retryAfter+`]]]`,
		`['default' => 'mysql', 'connections' => ['sqlite' => ['driver' => 'sqlite', 'database' => '`+path+`']]]`,
	)
}

func TestDatabaseDepthsSortsEveryKindOfRow(t *testing.T) {
	t.Parallel()

	path, _ := sqliteJobs(t,
		job{queue: testQueue, reservedAt: nil, availableAt: -10},
		job{queue: testQueue, reservedAt: nil, availableAt: 0},
		job{queue: testQueue, reservedAt: nil, availableAt: 60},
		job{queue: testQueue, reservedAt: testNow - 30, availableAt: -40},
		job{queue: testQueue, reservedAt: testNow - shortRetryAfter, availableAt: -100},
		job{queue: testOtherQueue, reservedAt: nil, availableAt: -10},
		job{queue: testHashTagged, reservedAt: nil, availableAt: 3600},
	)

	probe := newTestProbe(t, databaseProject(t, path, "90"), testDatabaseConn)

	wantDepths(t, probe, []string{testEmptyQueue, testQueue, testHashTagged}, []Depth{
		{Queue: testEmptyQueue, Pending: 0, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
		{Queue: testQueue, Pending: 3, Reserved: 1, Delayed: 1, NextDue: time.Time{}},
		{Queue: testHashTagged, Pending: 0, Reserved: 0, Delayed: 1, NextDue: time.Time{}},
	})
}

func TestDatabaseStaleReservationIsNeitherPendingNorReserved(t *testing.T) {
	t.Parallel()

	path, _ := sqliteJobs(t,
		job{queue: testQueue, reservedAt: testNow - 60, availableAt: -60},
		job{queue: testQueue, reservedAt: testNow - 5400, availableAt: -5400},
		job{queue: testQueue, reservedAt: testNow - longRetryAfter, availableAt: -longRetryAfter},
	)

	probe := newTestProbe(t, databaseProject(t, path, "7200"), testDatabaseConn)

	wantDepths(
		t,
		probe,
		[]string{testQueue},
		[]Depth{{Queue: testQueue, Pending: 1, Reserved: 1, Delayed: 0, NextDue: time.Time{}}},
	)
}

type countingDB struct {
	*sql.DB

	queries []string
}

func (c *countingDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.queries = append(c.queries, query)

	return c.DB.QueryContext(ctx, query, args...) //nolint:wrapcheck // a transparent test wrapper
}

func TestDatabaseDepthsIsOneStatementForAllQueues(t *testing.T) {
	t.Parallel()

	_, db := sqliteJobs(t, job{queue: testOtherQueue, reservedAt: nil, availableAt: 0})
	counting := &countingDB{DB: db, queries: nil}
	probe := &databaseProbe{
		db:     counting,
		driver: dbconn.SQLite,
		table:  defaultJobsTable,
		cut:    cutoffs{retryAfter: defaultRetryAfter, staleAfter: staleAfter},
	}

	queues := []string{testQueue, testOtherQueue, testEmptyQueue, testHashTagged}

	_, err := probe.Depths(t.Context(), queues, testTime())
	if err != nil {
		t.Fatal(err)
	}

	if len(counting.queries) != 1 {
		t.Errorf("statements for %d queues = %d, want 1: %q", len(queues), len(counting.queries), counting.queries)
	}
}

func TestDatabaseDepthQueryUsesJobsQueueIndex(t *testing.T) {
	t.Parallel()

	_, db := sqliteJobs(t)
	queues := []string{testQueue, testOtherQueue, testEmptyQueue}

	rows, err := db.QueryContext(t.Context(),
		"EXPLAIN QUERY PLAN "+depthQuery(dbconn.SQLite, defaultJobsTable, len(queues)),
		depthQueryArgs(queues, testCutoffs(), testTime())...)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = rows.Close() }()

	var plan []string

	for rows.Next() {
		var (
			id, parent, unused int
			detail             string
		)

		err = rows.Scan(&id, &parent, &unused, &detail)
		if err != nil {
			t.Fatal(err)
		}

		plan = append(plan, detail)
	}

	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}

	usesIndex := slices.ContainsFunc(plan, func(d string) bool { return strings.Contains(d, sqliteUsingIndex) })
	scans := slices.ContainsFunc(plan, func(d string) bool { return strings.HasPrefix(d, sqliteScanPrefix) })

	if !usesIndex || scans {
		t.Errorf("plan %q does not search %s", plan, jobsQueueIndex)
	}
}

func failoverProject(t *testing.T, connections string) *laravel.Project {
	t.Helper()

	return newProject(t, `['connections' => [
		'failover' => ['driver' => 'failover', 'connections' => `+connections+`],
		'backup' => ['driver' => 'failover', 'connections' => ['database', 'failover']],
		'redis' => ['driver' => 'redis', 'queue' => '`+testHighQueue+`'],
		'database' => ['driver' => 'database'],
		'sync' => ['driver' => 'sync'],
		'aws' => ['driver' => 'sqs'],
	]]`, `[]`)
}

func TestResolveExpandsAFailoverConnectionToItsConnections(t *testing.T) {
	t.Parallel()

	resolved, err := Resolve(
		failoverProject(t, `['redis', 'database', 'redis', 'aws', 'sync']`),
		testFailover,
	)
	if err != nil {
		t.Fatal(err)
	}

	wantRoutes(t, resolved)

	workers := resolved.Workers()
	if !resolved.Expanded() || resolved.Driver() != DriverFailover || len(workers) != 3 || resolved.Idle() != "" ||
		workers[0].Queue() != testHighQueue || workers[1].Queue() != defaultQueue {
		t.Fatalf("resolved %+v, want the failover connection expanded to three worker connections on their own queues",
			resolved)
	}
}

func wantRoutes(t *testing.T, resolved Resolved) {
	t.Helper()

	want := []Route{
		{Connection: testRedisConn, Driver: DriverRedis, Scaling: scaling.Auto, why: "", probed: nil},
		{Connection: testDatabaseConn, Driver: DriverDatabase, Scaling: scaling.Auto, why: "", probed: nil},
		{Connection: "aws", Driver: testUnprobed, Scaling: scaling.Fixed, why: "", probed: nil},
		{Connection: string(DriverSync), Driver: DriverSync, Scaling: scaling.None, why: "", probed: nil},
	}

	routes := resolved.Routes()
	if !slices.EqualFunc(routes, want, func(got, want Route) bool {
		return got.Connection == want.Connection && got.Driver == want.Driver && got.Scaling == want.Scaling
	}) {
		t.Fatalf("routes %+v, want %+v", routes, want)
	}
}

func TestResolveFailoverErrors(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		connections, name string
		want              error
		says              string
	}{
		"a loop": {
			connections: `['redis', 'backup']`,
			name:        testFailover,
			want:        errFailoverLoop,
			says:        "failover -> backup -> failover",
		},
		"no connections": {
			connections: `[]`,
			name:        testFailover,
			want:        errFailoverList,
			says:        "queue.connections.failover.connections",
		},
		"not a list": {connections: `'redis'`, name: testFailover, want: errFailoverList, says: `"failover"`},
		"an unconfigured member": {
			connections: `['redis', 'gone']`,
			name:        testFailover,
			want:        errNotConfigured,
			says:        `"gone"`,
		},
	}

	for name, test := range cases {
		_, err := Resolve(failoverProject(t, test.connections), test.name)
		if !errors.Is(err, test.want) || !strings.Contains(err.Error(), test.says) {
			t.Errorf("%s: Resolve = %v, want %v saying %s", name, err, test.want, test.says)
		}
	}
}

func TestLoadConnectionNamesWhereAFailoverConnectionsJobsRun(t *testing.T) {
	t.Parallel()

	_, err := LoadConnection(failoverProject(t, `['redis', 'database']`), testFailover)
	if !errors.Is(err, errNoWorkers) || !strings.Contains(err.Error(), "its jobs run on redis, database") {
		t.Fatalf("LoadConnection(failover) = %v, want errNoWorkers naming redis and database", err)
	}
}
