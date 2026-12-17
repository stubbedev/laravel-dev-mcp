package dbconn

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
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

// clusterSettings are the nodes of database.redis.clusters.<name> and the
// options its connector merges: database.redis.options, then
// database.redis.clusters.options, then the cluster's own options.
type clusterSettings struct {
	nodes   []map[string]any
	options map[string]any
}

func clusterConfig(proj *laravel.Project, name string) (clusterSettings, bool, error) {
	none := clusterSettings{nodes: nil, options: nil}

	value, found, err := optionalConfig(proj, redisClustersKey+"."+name)
	if err != nil || !found {
		return none, false, err
	}

	entries, own, err := clusterEntries(value)
	if err != nil {
		return none, true, err
	}

	options := map[string]any{}
	maps.Copy(options, proj.ConfigMap(redisOptionsKey))
	maps.Copy(options, proj.ConfigMap(redisClustersKey+"."+optionsKey))
	maps.Copy(options, own)

	nodes := make([]map[string]any, 0, len(entries))

	for index, entry := range entries {
		node, err := parseRedisConfig(entry)
		if err != nil {
			return none, true, fmt.Errorf("node %d: %w", index, err)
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

	for index, node := range c.nodes {
		addr, err := seedAddr(client, node)
		if err != nil {
			return seeds, fmt.Errorf("node %d: %w", index, err)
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

// seedAddr is the host:port of a node, which a cluster reaches over tcp
// only.
func seedAddr(client string, node map[string]any) (string, error) {
	if laravel.ScalarString(node[laravel.HostKey]) == "" || laravel.ScalarString(node[laravel.PortKey]) == "" {
		return "", fmt.Errorf("%w: a node needs a %s and a %s", ErrRedisConfig, laravel.HostKey, laravel.PortKey)
	}

	network, addr, err := redisEndpoint(client, node)
	if err != nil {
		return "", err
	}

	if network != resp.NetworkTCP {
		return "", fmt.Errorf("%w: a node is reached over tcp, not a unix socket", ErrRedisConfig)
	}

	return addr, nil
}

// phpRedisSeeds takes the credentials from options.password, which
// PhpRedis's RedisCluster takes as a password or as a [username, password]
// pair; the nodes' own credentials are not passed to it.
func phpRedisSeeds(seeds resp.ClusterSeeds, options map[string]any) resp.ClusterSeeds {
	auth := credentials("", options[keyPassword])
	seeds.Username, seeds.Password = auth.username, auth.password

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
