package dbconn

import (
	"cmp"
	"fmt"
	"maps"
	"net"
	"strconv"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/resp"
)

// Redis is a named redis connection as Laravel's RedisManager resolves it:
// the store its keys live in and the prefix its client puts in front of every
// key. The caller owns Store and must Close it.
type Redis struct {
	Store  resp.Store
	Prefix string
}

// OpenRedis resolves a named redis connection as Laravel's RedisManager
// does: database.redis.<name> is one server, else
// database.redis.clusters.<name> a Redis Cluster, else the REDIS_* env vars
// name one server, as Laravel's stock config reads them. The store is not
// connected yet. A config laraveld cannot connect with fails with an error
// wrapping ErrRedisConfig.
func OpenRedis(proj *laravel.Project, connection string) (Redis, error) {
	options := proj.ConfigMap(redisOptionsKey)

	if settings := proj.ConfigMap(redisConfigKey + connection); settings != nil {
		prefix, err := serverPrefix(options, settings)
		if err != nil {
			return Redis{}, fmt.Errorf("redis connection %q: %w", connection, err)
		}

		return Redis{Store: resp.NewStandalone(redisTarget(proj, settings)), Prefix: prefix}, nil
	}

	cluster, found, err := clusterConfig(proj, connection)
	if err != nil {
		return Redis{}, fmt.Errorf("redis cluster %q: %w", connection, err)
	}

	if !found {
		return Redis{
			Store:  resp.NewStandalone(redisTarget(proj, nil)),
			Prefix: laravel.ScalarString(options[laravel.PrefixKey]),
		}, nil
	}

	seeds, err := cluster.seeds(proj.ConfigStringOr(redisClientKey, clientPhpRedis))
	if err != nil {
		return Redis{}, fmt.Errorf("redis cluster %q: %w", connection, err)
	}

	return Redis{Store: resp.NewCluster(seeds), Prefix: laravel.ScalarString(cluster.options[laravel.PrefixKey])}, nil
}

// serverPrefix is the prefix of one server's connection, as PhpRedis's and
// Predis's connectors merge it: database.redis.options, then the
// connection's own options, then its prefix when that is not null.
func serverPrefix(options, settings map[string]any) (string, error) {
	own, err := optionalMap(settings[optionsKey], optionsKey)
	if err != nil {
		return "", err
	}

	merged := maps.Clone(options)
	if merged == nil {
		merged = map[string]any{}
	}

	maps.Copy(merged, own)

	if prefix := settings[laravel.PrefixKey]; prefix != nil {
		merged[laravel.PrefixKey] = prefix
	}

	return laravel.ScalarString(merged[laravel.PrefixKey]), nil
}

// redisTarget is the server one connection's settings name, falling back to
// the REDIS_* env vars.
func redisTarget(proj *laravel.Project, settings map[string]any) resp.Target {
	host := cmp.Or(laravel.ScalarString(settings[keyHost]), proj.Env("REDIS_HOST", stockHost))
	port := cmp.Or(laravel.ScalarString(settings[keyPort]), proj.Env("REDIS_PORT", "6379"))
	dbIndex, _ := strconv.Atoi(cmp.Or(laravel.ScalarString(settings[keyDatabase]), proj.Env("REDIS_DB", "0")))

	return resp.Target{
		Addr:     net.JoinHostPort(host, port),
		Username: cmp.Or(laravel.ScalarString(settings[keyUsername]), proj.Env("REDIS_USERNAME", "")),
		Password: cmp.Or(laravel.ScalarString(settings[keyPassword]), proj.Env("REDIS_PASSWORD", "")),
		DB:       dbIndex,
	}
}
