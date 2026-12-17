package dbconn

import (
	"errors"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/resp"
)

const (
	databaseConfig = "config/database.php"
	phpReturn      = "<?php return "
	clusterSeedA   = "10.0.0.1:7000"
	clusterSeedB   = "10.0.0.2:7001"
)

func redisProject(t *testing.T, redis string) *laravel.Project {
	t.Helper()

	return laraveltest.Project(t, laraveltest.Files{databaseConfig: phpReturn + "['redis' => " + redis + "];"})
}

func wantCluster(t *testing.T, proj *laravel.Project, connection string, want resp.ClusterSeeds) {
	t.Helper()

	redis, err := OpenRedis(proj, connection)
	if err != nil {
		t.Fatalf("OpenRedis(%s): %v", connection, err)
	}

	cluster, isCluster := redis.Store.(*resp.Cluster)
	if !isCluster {
		t.Fatalf("OpenRedis(%s) = %T, want a cluster", connection, redis.Store)
	}

	if got := cluster.Seeds(); got.Username != want.Username || got.Password != want.Password ||
		len(got.Addrs) != len(want.Addrs) || got.Addrs[0] != want.Addrs[0] || got.Addrs[1] != want.Addrs[1] {
		t.Errorf("seeds = %+v, want %+v", got, want)
	}
}

func TestOpenRedisReadsAPhpRedisClusterWithItsOptions(t *testing.T) {
	t.Parallel()

	proj := redisProject(t, `[
		'client' => 'phpredis',
		'options' => ['cluster' => 'redis', 'password' => 'base'],
		'clusters' => [
			'options' => ['password' => 'clusters'],
			'default' => [
				['host' => '10.0.0.1', 'port' => 7000, 'password' => 'ignored-by-phpredis'],
				['host' => '10.0.0.2', 'port' => '7001'],
				'options' => ['password' => ['user', 'own']],
			],
		],
	]`)

	wantCluster(t, proj, "default",
		resp.ClusterSeeds{Addrs: []string{clusterSeedA, clusterSeedB}, Username: "user", Password: "own"})
}

func TestOpenRedisReadsANativePredisCluster(t *testing.T) {
	t.Parallel()

	proj := redisProject(t, `[
		'client' => 'predis',
		'options' => ['cluster' => 'redis', 'parameters' => ['password' => 'secret']],
		'clusters' => ['cache' => [
			['host' => '10.0.0.1', 'port' => 7000],
			['host' => '10.0.0.2', 'port' => 7001],
		]],
	]`)

	wantCluster(t, proj, "cache",
		resp.ClusterSeeds{Addrs: []string{clusterSeedA, clusterSeedB}, Username: "", Password: "secret"})
}

func TestOpenRedisReadsClusterNodeURLs(t *testing.T) {
	t.Parallel()

	proj := redisProject(t, `[
		'clusters' => ['default' => ['redis://10.0.0.1:7000', ['url' => 'tcp://10.0.0.2:7001', 'host' => 'ignored']]],
	]`)

	wantCluster(
		t,
		proj,
		"default",
		resp.ClusterSeeds{Addrs: []string{clusterSeedA, clusterSeedB}, Username: "", Password: ""},
	)
}

func TestOpenRedisRefusesClusterConfigsItCannotConnectWith(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"predis sharding": `['client' => 'predis', 'clusters' => ['default' => [['host' => 'a', 'port' => 1]]]]`,
		"tls node":        `['clusters' => ['default' => [['host' => 'a', 'port' => 1, 'scheme' => 'tls']]]]`,
		"tls node url":    `['clusters' => ['default' => [['url' => 'rediss://a:1']]]]`,
		"tls node host":   `['clusters' => ['default' => [['host' => 'tls://a', 'port' => 1]]]]`,
		"socket node":     `['clusters' => ['default' => [['host' => '/run/redis.sock', 'port' => 1]]]]`,
		"no port":         `['clusters' => ['default' => [['host' => 'a']]]]`,
		"no nodes":        `['clusters' => ['default' => []]]`,
		"unknown client":  `['client' => 'other', 'clusters' => ['default' => [['host' => 'a', 'port' => 1]]]]`,
	}

	for name, redis := range cases {
		_, err := OpenRedis(redisProject(t, redis), "default")
		if !errors.Is(err, ErrRedisConfig) {
			t.Errorf("%s: OpenRedis = %v, want ErrRedisConfig", name, err)
		}
	}
}

func TestOpenRedisPrefersAConnectionOverAClusterOfTheSameName(t *testing.T) {
	t.Parallel()

	proj := redisProject(t, `[
		'default' => ['host' => '10.0.0.9', 'port' => 6379],
		'clusters' => ['default' => [['host' => '10.0.0.1', 'port' => 7000]]],
	]`)

	redis, err := OpenRedis(proj, "default")
	if err != nil {
		t.Fatal(err)
	}

	if _, isStandalone := redis.Store.(*resp.Standalone); !isStandalone {
		t.Errorf("OpenRedis = %T, want the standalone connection, as RedisManager resolves it first", redis.Store)
	}
}
