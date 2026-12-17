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

	store, err := RedisStore(proj, connection)
	if err != nil {
		t.Fatalf("RedisStore(%s): %v", connection, err)
	}

	cluster, isCluster := store.(*resp.Cluster)
	if !isCluster {
		t.Fatalf("RedisStore(%s) = %T, want a cluster", connection, store)
	}

	if got := cluster.Seeds(); got.Username != want.Username || got.Password != want.Password ||
		len(got.Addrs) != len(want.Addrs) || got.Addrs[0] != want.Addrs[0] || got.Addrs[1] != want.Addrs[1] {
		t.Errorf("seeds = %+v, want %+v", got, want)
	}
}

func TestRedisStoreReadsAPhpRedisClusterWithItsOptions(t *testing.T) {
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

func TestRedisStoreReadsANativePredisCluster(t *testing.T) {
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

func TestRedisStoreRefusesClusterConfigsItCannotConnectWith(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"predis sharding": `['client' => 'predis', 'clusters' => ['default' => [['host' => 'a', 'port' => 1]]]]`,
		"tls node":        `['clusters' => ['default' => [['host' => 'a', 'port' => 1, 'scheme' => 'tls']]]]`,
		"node url":        `['clusters' => ['default' => [['url' => 'redis://a:1']]]]`,
		"no port":         `['clusters' => ['default' => [['host' => 'a']]]]`,
		"no nodes":        `['clusters' => ['default' => []]]`,
		"unknown client":  `['client' => 'other', 'clusters' => ['default' => [['host' => 'a', 'port' => 1]]]]`,
	}

	for name, redis := range cases {
		_, err := RedisStore(redisProject(t, redis), "default")
		if !errors.Is(err, ErrRedisConfig) {
			t.Errorf("%s: RedisStore = %v, want ErrRedisConfig", name, err)
		}
	}
}

func TestRedisStorePrefersAConnectionOverAClusterOfTheSameName(t *testing.T) {
	t.Parallel()

	proj := redisProject(t, `[
		'default' => ['host' => '10.0.0.9', 'port' => 6379],
		'clusters' => ['default' => [['host' => '10.0.0.1', 'port' => 7000]]],
	]`)

	store, err := RedisStore(proj, "default")
	if err != nil {
		t.Fatal(err)
	}

	if _, isStandalone := store.(*resp.Standalone); !isStandalone {
		t.Errorf("RedisStore = %T, want the standalone connection, as RedisManager resolves it first", store)
	}
}
