package dbconn

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/resp"
)

// Keys of config('database.redis') a cluster connection is read from, as
// laravel/framework 12.x's RedisManager and its connectors read them.
const (
	redisClientKey   = redisConfigKey + "client"
	redisOptionsKey  = redisConfigKey + "options"
	redisClustersKey = redisConfigKey + "clusters"
	optionsKey       = "options"
	keyCluster       = "cluster"
	keyParameters    = "parameters"
	keyScheme        = "scheme"
	keyURL           = "url"
)

// The redis clients Laravel connects with, and the value of options.cluster
// that makes Predis treat a cluster as a Redis Cluster rather than shard keys
// between its nodes itself.
const (
	clientPhpRedis = "phpredis"
	clientPredis   = "predis"
	nativeCluster  = "redis"
	// credentialPair is a [username, password] password option.
	credentialPair = 2
)

// ErrRedisConfig is a redis connection whose config laraveld cannot connect
// with.
var ErrRedisConfig = errors.New("unusable redis connection config")

// RedisStore is the store a named redis connection reads keys from, as
// Laravel's RedisManager resolves the name: database.redis.<name> is one
// server, else database.redis.clusters.<name> a Redis Cluster, else the
// REDIS_* env vars name one server, as RedisTarget reads them. A cluster
// config laraveld cannot connect with fails with an error wrapping
// ErrRedisConfig.
//
//nolint:ireturn // a standalone server or a cluster, as the app configures the connection
func RedisStore(proj *laravel.Project, connection string) (resp.Store, error) {
	if proj.ConfigMap(redisConfigKey+connection) != nil {
		return resp.NewStandalone(RedisTarget(proj, connection)), nil
	}

	cluster, found, err := clusterConfig(proj, connection)
	if err != nil {
		return nil, fmt.Errorf("redis cluster %q: %w", connection, err)
	}

	if !found {
		return resp.NewStandalone(RedisTarget(proj, connection)), nil
	}

	seeds, err := cluster.seeds(proj.ConfigStringOr(redisClientKey, clientPhpRedis))
	if err != nil {
		return nil, fmt.Errorf("redis cluster %q: %w", connection, err)
	}

	return resp.NewCluster(seeds), nil
}

// clusterSettings are the nodes of database.redis.clusters.<name> and the
// options its connector merges: database.redis.options, then
// database.redis.clusters.options, then the cluster's own options.
type clusterSettings struct {
	nodes   []map[string]any
	options map[string]any
}

func clusterConfig(proj *laravel.Project, name string) (clusterSettings, bool, error) {
	none := clusterSettings{nodes: nil, options: nil}

	value, err := proj.Config(redisClustersKey + "." + name)
	if err != nil {
		return none, false, fmt.Errorf("read %s: %w", redisClustersKey, err)
	}

	if !value.Found {
		return none, false, nil
	}

	entries, own, err := clusterEntries(value.Value)
	if err != nil {
		return none, true, err
	}

	options := map[string]any{}
	maps.Copy(options, proj.ConfigMap(redisOptionsKey))
	maps.Copy(options, proj.ConfigMap(redisClustersKey+"."+optionsKey))
	maps.Copy(options, own)

	nodes := make([]map[string]any, 0, len(entries))

	for _, entry := range entries {
		node, isMap := entry.(map[string]any)
		if !isMap {
			return none, true, fmt.Errorf("%w: node %v is not an array", ErrRedisConfig, entry)
		}

		nodes = append(nodes, node)
	}

	return clusterSettings{nodes: nodes, options: options}, true, nil
}

// clusterEntries splits a cluster's config into its nodes, in order, and its
// own options, which PHP keeps in the same array under "options".
func clusterEntries(value any) ([]any, map[string]any, error) {
	if list, isList := value.([]any); isList {
		return list, nil, nil
	}

	keyed, isMap := value.(map[string]any)
	if !isMap {
		return nil, nil, fmt.Errorf("%w: %v is not a list of nodes", ErrRedisConfig, value)
	}

	own, err := optionalMap(keyed[optionsKey], optionsKey)
	if err != nil {
		return nil, nil, err
	}

	indices := make([]int, 0, len(keyed))

	for key := range keyed {
		if key == optionsKey {
			continue
		}

		index, err := strconv.Atoi(key)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %q is neither a node nor %s", ErrRedisConfig, key, optionsKey)
		}

		indices = append(indices, index)
	}

	slices.Sort(indices)

	nodes := make([]any, 0, len(indices))
	for _, index := range indices {
		nodes = append(nodes, keyed[strconv.Itoa(index)])
	}

	return nodes, own, nil
}

func (c clusterSettings) seeds(client string) (resp.ClusterSeeds, error) {
	var seeds resp.ClusterSeeds

	if len(c.nodes) == 0 {
		return seeds, fmt.Errorf("%w: no nodes", ErrRedisConfig)
	}

	for _, node := range c.nodes {
		addr, err := seedAddr(node)
		if err != nil {
			return seeds, err
		}

		seeds.Addrs = append(seeds.Addrs, addr)
	}

	switch client {
	case clientPhpRedis:
		return phpRedisSeeds(seeds, c.options), nil
	case clientPredis:
		return c.predisSeeds(seeds)
	default:
		return seeds, fmt.Errorf("%w: client %q (supported: %s, %s)",
			ErrRedisConfig, client, clientPhpRedis, clientPredis)
	}
}

func seedAddr(node map[string]any) (string, error) {
	if url := laravel.ScalarString(node[keyURL]); url != "" {
		return "", fmt.Errorf("%w: node url %q; set host and port instead", ErrRedisConfig, url)
	}

	if scheme := laravel.ScalarString(node[keyScheme]); scheme != "" && scheme != "tcp" {
		return "", fmt.Errorf("%w: node scheme %q; laraveld connects over plain tcp only", ErrRedisConfig, scheme)
	}

	host, port := laravel.ScalarString(node[keyHost]), laravel.ScalarString(node[keyPort])
	if host == "" || port == "" {
		return "", fmt.Errorf("%w: node %v needs a host and a port", ErrRedisConfig, node)
	}

	return net.JoinHostPort(host, port), nil
}

// phpRedisSeeds takes the credentials from options.password, which
// PhpRedis's RedisCluster takes as a password or as a [username, password]
// pair; the nodes' own credentials are not passed to it.
func phpRedisSeeds(seeds resp.ClusterSeeds, options map[string]any) resp.ClusterSeeds {
	if pair, isPair := options[keyPassword].([]any); isPair && len(pair) == credentialPair {
		seeds.Username, seeds.Password = laravel.ScalarString(pair[0]), laravel.ScalarString(pair[1])

		return seeds
	}

	seeds.Password = laravel.ScalarString(options[keyPassword])

	return seeds
}

func optionalMap(value any, name string) (map[string]any, error) {
	if value == nil {
		return map[string]any{}, nil
	}

	m, isMap := value.(map[string]any)
	if !isMap {
		return nil, fmt.Errorf("%w: %s %v is not an array", ErrRedisConfig, name, value)
	}

	return m, nil
}

// predisSeeds checks that Predis treats the nodes as a Redis Cluster and takes
// the credentials every node is given: its own, else options.parameters.
func (c clusterSettings) predisSeeds(seeds resp.ClusterSeeds) (resp.ClusterSeeds, error) {
	if mode := laravel.ScalarString(c.options[keyCluster]); mode != nativeCluster {
		return seeds, fmt.Errorf(
			"%w: predis shards keys between the nodes itself unless options.%s is %q (it is %q)",
			ErrRedisConfig, keyCluster, nativeCluster, mode,
		)
	}

	defaults, err := optionalMap(c.options[keyParameters], keyParameters)
	if err != nil {
		return seeds, err
	}

	for index, node := range c.nodes {
		username := cmp.Or(laravel.ScalarString(node[keyUsername]), laravel.ScalarString(defaults[keyUsername]))
		password := cmp.Or(laravel.ScalarString(node[keyPassword]), laravel.ScalarString(defaults[keyPassword]))

		if index > 0 && (username != seeds.Username || password != seeds.Password) {
			return seeds, fmt.Errorf("%w: the nodes have different credentials", ErrRedisConfig)
		}

		seeds.Username, seeds.Password = username, password
	}

	return seeds, nil
}
