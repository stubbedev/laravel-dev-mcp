package app

import (
	"cmp"
	"context"
	"crypto/sha1" //nolint:gosec // hashes file-cache paths like Laravel's FileStore; not a security primitive
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/beanstalk"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/dbconn"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/resp"
)

func sha1Hex(s string) string {
	h := sha1.Sum([]byte(s)) //nolint:gosec // file-cache path hashing, not security

	return hex.EncodeToString(h[:])
}

// state.go inspects live backend state: cache entries and queue/failed jobs,
// across the database, redis (via the built-in RESP client), and file backends.
// Connection/driver settings come from config/cache.php, config/queue.php and
// config/database.php (env-resolved), so it honors the `env` arg too — e.g.
// env=testing to look at the test database's queue.

var identRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// state tool kinds.
const (
	stateKindCache = "cache"
	stateKindQueue = "queue"
)

const (
	// stateDefaultName is Laravel's stock name for the cache's redis
	// connection and database table alike.
	stateDefaultName = "cache"
	// stateKeyStore is the result key naming the inspected cache store.
	stateKeyStore = "store"
	// stateArgKey is the state tool's argument naming the cache key to read.
	stateArgKey = "key"
	// stateArgQueue is the state tool's argument naming the queues to sample.
	stateArgQueue = "queue"
	// stateKeyFile is the result key naming a file-cache entry's path.
	stateKeyFile = "file"
	// stateCacheSampleKeys caps the key sample a cache overview lists.
	stateCacheSampleKeys = 50
	// stateQueueSampleSize caps the waiting and failed jobs a queue shows.
	stateQueueSampleSize = 10
	// stateKeyQueues is the result key listing the inspected queues.
	stateKeyQueues = "queues"
	// stateKeyDepthsError is the result key for a failed backlog count.
	stateKeyDepthsError = "depths_error"
	// stateKeySample is the result key for the first waiting jobs.
	stateKeySample = "sample"
	// stateKeySampleError is the result key for a failed job sample.
	stateKeySampleError = "sample_error"
	// stateKeyConnectionError is the result key for a queue connection that
	// does not resolve.
	stateKeyConnectionError = "connection_error"
	// stateKeyConnections is the result key listing the connections a
	// failover queue connection stands for.
	stateKeyConnections = "connections"
	// stateKeyScaling is the result key for how laraveld runs a queue
	// connection's workers.
	stateKeyScaling = "scaling"
	// fileCacheExpiryLen is the length of the expiry timestamp that prefixes
	// every FileStore entry.
	fileCacheExpiryLen = 10
	// failedJobsConfigKey is the config Laravel's queue.failer is built from.
	failedJobsConfigKey = "queue.failed"
	// stateKeyFailed is the result key for the failed jobs count.
	stateKeyFailed = "failed"
	// stateKeyFailedCapped is the result key telling that more failed jobs
	// exist than the count reports.
	stateKeyFailedCapped = "failed_capped"
	// stateFailedCountLimit caps the failed jobs the count reads.
	stateFailedCountLimit = 1000
	// stateKeyFailedSample is the result key for the latest failed jobs.
	stateKeyFailedSample = "failed_sample"
	// stateKeyFailedError is the result key for unreadable failed jobs.
	stateKeyFailedError = "failed_error"
)

// failedDriver is a queue.failed.driver value: the provider Laravel's
// queue.failer stores failed jobs with.
type failedDriver string

// The queue.failed drivers QueueServiceProvider tells apart.
const (
	failedDatabaseUUIDs failedDriver = "database-uuids"
	failedFile          failedDriver = "file"
	failedDynamoDB      failedDriver = "dynamodb"
	failedNull          failedDriver = "null"
)

var (
	errStateUnsafeName     = errors.New("unsafe")
	errFailedNotInDatabase = errors.New("failed jobs are not stored in a database")
	errFailedNoTable       = errors.New("names no failed jobs table")
	errNoQueueSample       = errors.New("cannot list the waiting jobs of queue driver")
	errQueueHead           = errors.New("unexpected reply reading a queue head")
)

func state(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (toolResult, error) {
	proj, err := resolveProject(ctx, req, argString(args, "env"))
	if err != nil {
		return toolResult{}, err
	}

	switch strings.ToLower(argString(args, "kind")) {
	case stateKindCache:
		return stateCache(ctx, proj, args)
	case stateKindQueue:
		return stateQueue(ctx, proj, args)
	default:
		return toolErrResult("Refused: `kind` is required (cache or queue)."), nil
	}
}

// ── cache ────────────────────────────────────────────────────────────────────

// cacheStore is one of config/cache.php's stores.
type cacheStore struct {
	name   string
	config map[string]any
}

func stateCache(ctx context.Context, proj *laravel.Project, args map[string]any) (toolResult, error) {
	name := argString(args, "store")
	if name == "" {
		name = proj.ConfigStringOr(
			"cache.default", proj.EnvOr("CACHE_STORE", proj.EnvOr("CACHE_DRIVER", string(cacheFile))),
		)
	}

	store := cacheStore{name: name, config: proj.ConfigMap("cache.stores." + name)}
	driver := cacheDriver(cmp.Or(laravel.ScalarString(store.config[laravel.DriverKey]), name))
	key := argString(args, stateArgKey)

	switch driver {
	case cacheRedis:
		return stateCacheRedis(ctx, proj, store, key)
	case cacheDatabase:
		return stateCacheDatabase(ctx, proj, store, key)
	case cacheFile:
		return jsonResult(ctx, stateCacheFile(proj, store, key)), nil
	default:
		return jsonResult(ctx, map[string]any{
			stateKeyStore: name, laravel.DriverKey: driver,
			keyNote: "live inspection supported for redis, database, file stores only",
		}), nil
	}
}

// cachePrefix is the prefix Laravel's cache puts in front of every key of
// store: the store's own prefix when it sets one, even an empty one, else
// cache.prefix, as CacheManager::getPrefix resolves it.
func cachePrefix(proj *laravel.Project, store cacheStore) string {
	if own := store.config[laravel.PrefixKey]; own != nil {
		return laravel.ScalarString(own)
	}

	return proj.ConfigStringOr("cache.prefix", proj.EnvOr("CACHE_PREFIX", ""))
}

func stateCacheRedis(ctx context.Context, proj *laravel.Project, store cacheStore, key string) (toolResult, error) {
	conn := cmp.Or(laravel.ScalarString(store.config[laravel.ConnectionKey]), stateDefaultName)

	opened, err := dbconn.OpenRedis(proj, conn)
	if err != nil {
		return toolResult{}, fmt.Errorf("the cache's redis: %w", err)
	}

	redis, prefix := opened.Store, opened.Prefix+cachePrefix(proj, store)
	defer func() { _ = redis.Close() }()

	primaries, err := redis.Primaries(ctx)
	if err != nil {
		return toolResult{}, fmt.Errorf("connect to the cache's redis: %w", err)
	}

	out := map[string]any{
		stateKeyStore: store.name, laravel.DriverKey: cacheRedis, laravel.ConnectionKey: conn,
		"addresses": resp.Addrs(primaries), "db": primaries[0].DB, "key_prefix": prefix,
	}
	if key != "" {
		found, lookupErr := redisCacheLookup(ctx, redis, prefix, key)
		if lookupErr != nil {
			return toolResult{}, fmt.Errorf("look up %q in the cache's redis: %w", key, lookupErr)
		}

		maps.Copy(out, found)

		return jsonResult(ctx, out), nil
	}

	out["dbsize"], err = resp.DBSize(ctx, redis)
	if err != nil {
		return toolResult{}, fmt.Errorf("count the keys of the cache's redis: %w", err)
	}

	out["sample_keys"], err = resp.Scan(ctx, redis, resp.GlobEscape(prefix)+"*", stateCacheSampleKeys)
	if err != nil {
		return toolResult{}, fmt.Errorf("sample the keys of the cache's redis: %w", err)
	}

	return jsonResult(ctx, out), nil
}

// cacheKeyCandidates are the keys a cache lookup of key tries, in order: with
// the cache prefix, then without it.
func cacheKeyCandidates(prefix, key string) []string {
	return slices.Compact([]string{prefix + key, key})
}

// cacheNotFound is the answer to a lookup that found none of candidates.
func cacheNotFound(candidates []string) map[string]any {
	return map[string]any{"found": false, "tried": candidates}
}

// redisCacheLookup is key's value and time to live, tried with and without
// the cache prefix.
func redisCacheLookup(ctx context.Context, store resp.Store, prefix, key string) (map[string]any, error) {
	candidates := cacheKeyCandidates(prefix, key)

	for _, candidate := range candidates {
		replies, err := store.Transact(ctx, [][]string{{resp.CommandGet, candidate}, {resp.CommandTTL, candidate}})
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", candidate, err)
		}

		val, found := replies[0].(string)
		if !found {
			continue
		}

		return map[string]any{
			"key": candidate, "value": decodeMaybe(val), "ttl_seconds": replies[1], "found": true,
		}, nil
	}

	return cacheNotFound(candidates), nil
}

func stateCacheDatabase(ctx context.Context, proj *laravel.Project, store cacheStore, key string) (toolResult, error) {
	read := databaseCacheRead(store, cachePrefix(proj, store), key)

	res, err := readTable(ctx, proj, read)
	if err != nil {
		return toolResult{}, err
	}

	out := map[string]any{stateKeyStore: store.name, laravel.DriverKey: cacheDatabase, laravel.TableKey: read.table}
	if read.filter == nil {
		out["entries"] = rowsToMaps(res)

		return jsonResult(ctx, out), nil
	}

	maps.Copy(out, databaseCacheLookup(rowsToMaps(res), read.filter.vals))

	return jsonResult(ctx, out), nil
}

// databaseCacheRead is the read of store's cache table: the rows of key's
// candidates, looked up by the table's primary key, or a sample of the first
// keys when key is empty.
func databaseCacheRead(store cacheStore, prefix, key string) tableRead {
	read := tableRead{
		conn:   laravel.ScalarString(store.config[laravel.ConnectionKey]),
		table:  cmp.Or(laravel.ScalarString(store.config[laravel.TableKey]), stateDefaultName),
		filter: nil,
		order:  sortKey{col: cacheKeyColumn, dir: sortAscending},
		limit:  stateCacheSampleKeys,
	}
	if key == "" {
		return read
	}

	candidates := cacheKeyCandidates(prefix, key)
	read.filter = &tableFilter{col: cacheKeyColumn, vals: candidates}
	read.limit = len(candidates)

	return read
}

// databaseCacheLookup is the row of the first of candidates that rows hold.
func databaseCacheLookup(rows []map[string]any, candidates []string) map[string]any {
	for _, candidate := range candidates {
		idx := slices.IndexFunc(rows, func(row map[string]any) bool { return row[cacheKeyColumn] == candidate })
		if idx >= 0 {
			found := maps.Clone(rows[idx])
			found["found"] = true

			return found
		}
	}

	return cacheNotFound(candidates)
}

func stateCacheFile(proj *laravel.Project, store cacheStore, key string) map[string]any {
	dir := cmp.Or(laravel.ScalarString(store.config[keyPath]), proj.Path(storageDir, "framework", "cache", "data"))

	out := map[string]any{stateKeyStore: store.name, laravel.DriverKey: cacheFile, keyPath: dir}
	if key == "" {
		out["files"] = countFiles(dir)
		out[keyNote] = "pass a key to read its value"

		return out
	}
	// FileStore path: sha1(prefix+key) chunked into /AA/BB/<hash>. The prefix the
	// store sees is version-dependent, so try with and without the prefix.
	for _, candidate := range []string{key, cachePrefix(proj, store) + key} {
		path := fileCachePath(dir, candidate)

		raw, err := os.ReadFile(path) //nolint:gosec // G304: reading the app's own file-cache entry is the point
		if err != nil {
			continue
		}

		out["key"], out[stateKeyFile], out["value"], out["found"] = candidate, path, string(
			raw[min(len(raw), fileCacheExpiryLen):],
		), true
		out[keyNote] = "value is PHP-serialized (returned raw)"

		return out
	}

	out["found"] = false

	return out
}

func fileCachePath(dir, key string) string {
	h := sha1Hex(key)

	return filepath.Join(dir, h[0:2], h[2:4], h)
}

// ── queue ────────────────────────────────────────────────────────────────────

func stateQueue(ctx context.Context, proj *laravel.Project, args map[string]any) (toolResult, error) {
	name := queue.ConnectionName(proj, argString(args, laravel.ConnectionKey))
	out := map[string]any{laravel.ConnectionKey: name}

	resolved, err := queue.Resolve(proj, name)
	if err != nil {
		out[stateKeyConnectionError] = err.Error()
	} else {
		maps.Copy(out, stateQueueRoutes(ctx, proj, resolved, argString(args, stateArgQueue)))
	}

	maps.Copy(out, stateFailedJobs(ctx, proj))

	return jsonResult(ctx, out), nil
}

// stateQueueRoutes is the state of the one connection resolved runs on, or,
// when resolved stands for several, its driver and the state of each.
func stateQueueRoutes(ctx context.Context, proj *laravel.Project, resolved queue.Resolved, arg string) map[string]any {
	routes := make([]map[string]any, len(resolved.Routes()))
	for i, route := range resolved.Routes() {
		routes[i] = stateQueueRoute(ctx, proj, route, arg)
	}

	if !resolved.Expanded() {
		return routes[0]
	}

	return map[string]any{laravel.DriverKey: resolved.Driver(), stateKeyConnections: routes}
}

// stateQueueRoute is the driver of route, how laraveld runs its workers and,
// when laraveld reads its backlog, the depths and first waiting jobs of the
// queues named in arg.
func stateQueueRoute(ctx context.Context, proj *laravel.Project, route queue.Route, arg string) map[string]any {
	out := map[string]any{
		laravel.ConnectionKey: route.Connection,
		laravel.DriverKey:     route.Driver,
		stateKeyScaling:       route.Scaling,
	}

	probed, ok := route.Probed()
	if !ok {
		out[keyNote] = route.Note()

		return out
	}

	maps.Copy(out, stateQueueJobs(ctx, proj, probed, arg))

	return out
}

// stateFailedJobs is the count, up to stateFailedCountLimit, and the latest of
// the failed jobs.
func stateFailedJobs(ctx context.Context, proj *laravel.Project) map[string]any {
	read, err := failedJobsRead(proj.ConfigMap(failedJobsConfigKey))
	if err != nil {
		return map[string]any{stateKeyFailedError: err.Error()}
	}

	sqlDB, table, err := openTable(ctx, proj, read)
	if err != nil {
		return map[string]any{stateKeyFailedError: err.Error()}
	}
	defer func() { _ = sqlDB.Close() }()

	count, err := countRows(ctx, sqlDB, table, read.order, stateFailedCountLimit)
	if err != nil {
		return map[string]any{stateKeyFailedError: err.Error()}
	}

	res, err := sampleRows(ctx, sqlDB, table, read)
	if err != nil {
		return map[string]any{stateKeyFailedError: err.Error()}
	}

	return map[string]any{
		stateKeyFailed:       count.rows,
		stateKeyFailedCapped: count.capped,
		stateKeyFailedSample: decodePayloads(rowsToMaps(res), stateQueueSampleSize),
	}
}

// failedJobsRead is the read of the table Laravel's queue.failer keeps failed
// jobs in, picked from the queue.failed config the way
// QueueServiceProvider::registerFailedJobServices picks its provider: none for
// the null, file and dynamodb drivers, else the database table queue.failed
// names, on its database connection (the default one when unset).
func failedJobsRead(config map[string]any) (tableRead, error) {
	rawDriver, hasDriver := config[laravel.DriverKey]
	driver := failedDriver(laravel.ScalarString(rawDriver))
	table := laravel.ScalarString(config[laravel.TableKey])

	switch {
	case hasDriver && (rawDriver == nil || driver == failedNull), driver == failedFile, driver == failedDynamoDB:
		return tableRead{}, fmt.Errorf("%w: %s.%s is %q",
			errFailedNotInDatabase, failedJobsConfigKey, laravel.DriverKey, cmp.Or(driver, failedNull))
	case table == "" && driver == failedDatabaseUUIDs:
		return tableRead{}, fmt.Errorf(
			"%s.%s is %q: %w",
			failedJobsConfigKey,
			laravel.DriverKey,
			driver,
			errFailedNoTable,
		)
	case table == "":
		return tableRead{}, fmt.Errorf(
			"%w: %s.%s is not set",
			errFailedNotInDatabase,
			failedJobsConfigKey,
			laravel.TableKey,
		)
	default:
		return tableRead{
			conn:   laravel.ScalarString(config[keyDatabase]),
			table:  table,
			filter: nil,
			order:  sortKey{col: jobIDColumn, dir: sortDescending},
			limit:  stateQueueSampleSize,
		}, nil
	}
}

// stateQueueJobs is the depths and the first waiting jobs of the queues named
// in arg, comma-separated; of the connection's own queue when arg names none.
func stateQueueJobs(ctx context.Context, proj *laravel.Project, probed queue.Probed, arg string) map[string]any {
	conn := probed.Connection()
	names := queueNames(arg, conn.Queue())
	out := map[string]any{}

	depths, err := queueDepths(ctx, proj, probed, names)
	if err != nil {
		out[stateKeyDepthsError] = err.Error()
	} else {
		out[stateKeyQueues] = depths
	}

	sample, err := queueSample(ctx, proj, conn, names)
	if err != nil {
		out[stateKeySampleError] = err.Error()
	} else {
		out[stateKeySample] = sample
	}

	return out
}

// queueNames splits the comma-separated queue argument, defaulting to
// fallback.
func queueNames(arg, fallback string) []string {
	var names []string

	for name := range strings.SplitSeq(arg, ",") {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			names = append(names, trimmed)
		}
	}

	if len(names) == 0 {
		return []string{fallback}
	}

	return names
}

// probeDepths reads the depths of queues through probe at the call's now,
// which decides which delayed jobs are due.
func probeDepths(ctx context.Context, probe queue.Probe, queues []string) ([]queue.Depth, error) {
	now, err := toolNow(ctx)
	if err != nil {
		return nil, err
	}

	depths, err := probe.Depths(ctx, queues, now)
	if err != nil {
		return nil, fmt.Errorf("read the queue depths: %w", err)
	}

	return depths, nil
}

// queueDepths is the pending, reserved and delayed counts of each queue.
func queueDepths(
	ctx context.Context,
	proj *laravel.Project,
	conn queue.Probed,
	names []string,
) ([]queue.Depth, error) {
	probe, err := queue.NewProbe(ctx, proj, conn)
	if err != nil {
		return nil, fmt.Errorf("open the queue probe: %w", err)
	}
	defer func() { _ = probe.Close() }()

	return probeDepths(ctx, probe, names)
}

// queueSampler reads the first waiting jobs of a connection's queues.
type queueSampler func(
	ctx context.Context,
	proj *laravel.Project,
	conn queue.Connection,
	names []string,
) ([]map[string]any, error)

// queueSamplers is the sampler of every queue driver the state tool lists
// waiting jobs of.
//
//nolint:gochecknoglobals // the driver table queueSample looks up
var queueSamplers = map[queue.Driver]queueSampler{
	queue.DriverRedis:      queueSampleRedis,
	queue.DriverDatabase:   queueSampleDatabase,
	queue.DriverBeanstalkd: queueSampleBeanstalkd,
}

// queueSample is the first waiting jobs of the queues.
func queueSample(
	ctx context.Context,
	proj *laravel.Project,
	conn queue.Connection,
	names []string,
) ([]map[string]any, error) {
	sample, ok := queueSamplers[conn.Driver()]
	if !ok {
		return nil, fmt.Errorf("%w %q", errNoQueueSample, conn.Driver())
	}

	return sample(ctx, proj, conn, names)
}

// queueSampleDatabase is the first jobs of a database queue's table.
func queueSampleDatabase(
	ctx context.Context,
	proj *laravel.Project,
	conn queue.Connection,
	names []string,
) ([]map[string]any, error) {
	res, err := readTable(ctx, proj, tableRead{
		conn:   conn.DatabaseConnection(),
		table:  conn.JobsTable(),
		filter: &tableFilter{col: jobQueueColumn, vals: names},
		order:  sortKey{col: jobIDColumn, dir: sortAscending},
		limit:  stateQueueSampleSize,
	})
	if err != nil {
		return nil, err
	}

	return decodePayloads(rowsToMaps(res), stateQueueSampleSize), nil
}

// queueSampleRedis is the head of each redis queue's ready list, read in as
// few transactions as the store allows.
func queueSampleRedis(
	ctx context.Context,
	proj *laravel.Project,
	conn queue.Connection,
	names []string,
) ([]map[string]any, error) {
	store, keys, err := conn.OpenRedis(proj)
	if err != nil {
		return nil, fmt.Errorf("the queue's redis: %w", err)
	}
	defer func() { _ = store.Close() }()

	last := strconv.Itoa(stateQueueSampleSize - 1)

	cmds := make([][]string, len(names))
	for i, name := range names {
		cmds[i] = []string{resp.CommandLRange, keys.List(name), "0", last}
	}

	replies, err := store.Transact(ctx, cmds)
	if err != nil {
		return nil, fmt.Errorf("read the queue heads: %w", err)
	}

	sample := make([]map[string]any, 0, stateQueueSampleSize)

	for idx, reply := range replies {
		items, isList := reply.([]any)
		if !isList {
			return nil, fmt.Errorf("%w: %s %s replied %v", errQueueHead, resp.CommandLRange, cmds[idx][1], reply)
		}

		for _, item := range items {
			sample = append(
				sample,
				map[string]any{jobQueueColumn: names[idx], jobPayloadColumn: decodeMaybe(fmt.Sprint(item))},
			)
		}
	}

	return sample[:min(len(sample), stateQueueSampleSize)], nil
}

// queueSampleBeanstalkd is the job at the head of each beanstalkd queue's
// ready jobs, peeked in one pipelined round trip.
func queueSampleBeanstalkd(
	ctx context.Context,
	_ *laravel.Project,
	conn queue.Connection,
	names []string,
) ([]map[string]any, error) {
	addr, err := conn.BeanstalkdAddr()
	if err != nil {
		return nil, fmt.Errorf("locate the queue's beanstalkd: %w", err)
	}

	client, err := beanstalk.Dial(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("connect to the queue's beanstalkd: %w", err)
	}
	defer func() { _ = client.Close() }()

	jobs, err := client.PeekReady(ctx, names)
	if err != nil {
		return nil, fmt.Errorf("read the queue heads: %w", err)
	}

	sample := make([]map[string]any, 0, min(len(jobs), stateQueueSampleSize))
	for _, job := range jobs[:min(len(jobs), stateQueueSampleSize)] {
		sample = append(
			sample,
			map[string]any{jobQueueColumn: job.Tube, jobPayloadColumn: decodeMaybe(string(job.Body))},
		)
	}

	return sample, nil
}

// ── shared table reads / decoding ────────────────────────────────────────────

// tableFilter narrows readTable to the rows whose column holds one of vals.
type tableFilter struct {
	col  string
	vals []string
}

// tableRead is what readTable reads: up to limit rows of table on the
// database connection conn, narrowed by filter when it is not nil. Rows come
// in order of the filter column, then of order, the table's unique key, so an
// index on the filter column (which carries the primary key) or on order
// serves the sort and the sample is the same on the same data.
type tableRead struct {
	conn   string
	table  string
	filter *tableFilter
	order  sortKey
	limit  int
}

// sortKey is a unique column of a table and the direction to read it in.
type sortKey struct {
	col string
	dir sortDirection
}

// sortDirection is an SQL ORDER BY direction.
type sortDirection string

// The ORDER BY directions.
const (
	sortAscending  sortDirection = "ASC"
	sortDescending sortDirection = "DESC"
)

// Columns of Laravel's own tables the samples filter, order and decode by: the
// primary key of the jobs and failed_jobs tables and of the cache table, the
// queue a job waits on and its payload, which samples of every driver list.
const (
	jobIDColumn      = "id"
	cacheKeyColumn   = "key"
	jobQueueColumn   = "queue"
	jobPayloadColumn = "payload"
)

// readTable returns the rows read asks for.
func readTable(ctx context.Context, proj *laravel.Project, read tableRead) (*queryResult, error) {
	sqlDB, table, err := openTable(ctx, proj, read)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sqlDB.Close() }()

	return sampleRows(ctx, sqlDB, table, read)
}

// openTable opens read's database connection and returns it with read's table
// name, prefixed as the connection configures. The name is validated against
// identRe, since it can't be bound as a parameter.
func openTable(ctx context.Context, proj *laravel.Project, read tableRead) (*dbconn.DB, string, error) {
	sqlDB, err := dbconn.OpenPinged(ctx, proj, read.conn)
	if err != nil {
		return nil, "", fmt.Errorf("open the database: %w", err)
	}

	table := sqlDB.Prefix + read.table
	if !identRe.MatchString(table) {
		_ = sqlDB.Close()

		return nil, "", fmt.Errorf("%w table name %q", errStateUnsafeName, table)
	}

	return sqlDB, table, nil
}

// rowCount is how many rows a table holds, counted up to a limit: capped
// when it holds more than rows.
type rowCount struct {
	rows   int
	capped bool
}

// countRows is how many rows table, already opened on sqlDB, holds, counting
// no further than limit rows in order.
func countRows(ctx context.Context, sqlDB *dbconn.DB, table string, order sortKey, limit int) (rowCount, error) {
	query, err := countQuery(sqlDB.Driver, table, order, limit)
	if err != nil {
		return rowCount{}, err
	}

	var total int

	err = sqlDB.QueryRowContext(ctx, query).Scan(&total)
	if err != nil {
		return rowCount{}, fmt.Errorf("count rows in %s: %w", table, err)
	}

	return rowCount{rows: min(total, limit), capped: total > limit}, nil
}

// countQuery is the statement that counts table's rows up to one past limit,
// reading them in order.
func countQuery(driver dbconn.Driver, table string, order sortKey, limit int) (string, error) {
	err := checkColumns(order.col)
	if err != nil {
		return "", err
	}

	return "SELECT COUNT(*) FROM (SELECT 1 FROM " + table + " ORDER BY " + orderTerm(driver, order) +
		" LIMIT " + strconv.Itoa(limit+1) + ") AS counted", nil
}

// sampleRows reads read's rows of table, already opened on sqlDB.
func sampleRows(ctx context.Context, sqlDB *dbconn.DB, table string, read tableRead) (*queryResult, error) {
	query, args, err := sampleQuery(sqlDB.Driver, table, read)
	if err != nil {
		return nil, err
	}

	return queryRows(ctx, sqlDB, query, args...)
}

// sampleQuery is the statement and arguments that read read's rows of table.
func sampleQuery(driver dbconn.Driver, table string, read tableRead) (string, []any, error) {
	cols := []string{read.order.col}
	if read.filter != nil {
		cols = append(cols, read.filter.col)
	}

	err := checkColumns(cols...)
	if err != nil {
		return "", nil, err
	}

	var (
		where, orderBy string
		args           []any
	)

	if filter := read.filter; filter != nil {
		col := driver.QuoteIdent(filter.col)
		where = " WHERE " + col + " IN (" + dbconn.Placeholders(len(filter.vals)) + ")"

		if filter.col != read.order.col {
			orderBy = orderTerm(driver, sortKey{col: filter.col, dir: read.order.dir}) + ", "
		}

		for _, val := range filter.vals {
			args = append(args, val)
		}
	}

	orderBy += orderTerm(driver, read.order)

	// Every column: these are Laravel's own tables, whose columns vary by version.
	//nolint:unqueryvet // table is identRe-validated; the full row is what the state tool shows
	query := "SELECT * FROM " + table + where + " ORDER BY " + orderBy + " LIMIT " + strconv.Itoa(read.limit)

	return driver.Rebind(query), args, nil
}

// checkColumns refuses the column names identRe does not match, since they
// can't be bound as parameters.
func checkColumns(cols ...string) error {
	for _, col := range cols {
		if !identRe.MatchString(col) {
			return fmt.Errorf("%w column name %q", errStateUnsafeName, col)
		}
	}

	return nil
}

// orderTerm is the ORDER BY term that reads by key.
func orderTerm(driver dbconn.Driver, key sortKey) string {
	return driver.QuoteIdent(key.col) + " " + string(key.dir)
}

func rowsToMaps(res *queryResult) []map[string]any {
	out := make([]map[string]any, 0, len(res.Rows))
	for _, row := range res.Rows {
		rowMap := make(map[string]any, len(res.Columns))
		for i, c := range res.Columns {
			if i < len(row) {
				rowMap[c] = row[i]
			}
		}

		out = append(out, rowMap)
	}

	return out
}

// decodePayloads turns each row's JSON `payload` column into a nested object for
// readability, capping the count.
func decodePayloads(rows []map[string]any, limit int) []map[string]any {
	rows = rows[:min(len(rows), limit)]

	for _, m := range rows {
		if pv, ok := m[jobPayloadColumn]; ok {
			m[jobPayloadColumn] = decodeMaybe(fmt.Sprint(pv))
		}
	}

	return rows
}

// decodeMaybe parses raw as JSON when it looks like JSON, else returns it as is.
func decodeMaybe(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return raw
	}

	var parsed any

	err := json.Unmarshal([]byte(trimmed), &parsed)
	if err == nil {
		return parsed
	}

	return raw
}

func countFiles(dir string) int {
	count := 0
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			count++
		}

		return nil
	})

	return count
}
