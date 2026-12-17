package dbconn

import (
	"errors"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/resp"
)

func mustOpenRedis(t *testing.T, proj *laravel.Project) Redis {
	t.Helper()

	redis, err := OpenRedis(proj, testConnection)
	if err != nil {
		t.Fatalf("OpenRedis(%s): %v", testConnection, err)
	}

	t.Cleanup(func() { _ = redis.Store.Close() })

	return redis
}

func primary(t *testing.T, redis Redis) resp.Target {
	t.Helper()

	primaries, err := redis.Store.Primaries(t.Context())
	if err != nil || len(primaries) != 1 {
		t.Fatalf("Primaries = %v, %v; want one server", primaries, err)
	}

	return primaries[0]
}

func TestOpenRedisTakesEnvNullAsNoPassword(t *testing.T) {
	t.Parallel()

	proj := laraveltest.Project(t, laraveltest.Files{laravel.DotEnv: "REDIS_PASSWORD=null\nREDIS_USERNAME=(empty)\n"})

	target := primary(t, mustOpenRedis(t, proj))
	if target.Password != "" || target.Username != "" {
		t.Errorf("credentials = %q, %q; want none, as env() gives null and ''", target.Username, target.Password)
	}
}

type prefixCase struct {
	name  string
	redis string
	want  string
}

const (
	testConnection = "default"
	testServerAddr = "10.0.0.5:6380"
	globalPrefix   = "global_"
	ownPrefix      = "own_"
	clustersPrefix = "clusters_"
	keyPrefix      = "key_"
	clusterNode    = `['host' => '10.0.0.1', 'port' => 7000]`
	globalOptions  = `'options' => ['prefix' => '` + globalPrefix + `'], `
	ownOptions     = `'options' => ['prefix' => '` + ownPrefix + `']`
	nullOptions    = `'options' => ['prefix' => null]`
	clusters       = `'clusters' => ['options' => ['prefix' => '` + clustersPrefix + `'], `
)

func prefixCases() []prefixCase {
	return []prefixCase{
		{name: "global options", redis: `['default' => ['host' => 'a']]`, want: globalPrefix},
		{name: "connection options", redis: `['default' => ['host' => 'a', ` + ownOptions + `]]`, want: ownPrefix},
		{name: "null connection option", redis: `['default' => ['host' => 'a', ` + nullOptions + `]]`, want: ""},
		{
			name:  "connection prefix",
			redis: `['default' => ['host' => 'a', 'prefix' => '` + keyPrefix + `', ` + ownOptions + `]]`,
			want:  keyPrefix,
		},
		{
			name:  "null connection prefix",
			redis: `['default' => ['host' => 'a', 'prefix' => null, ` + ownOptions + `]]`,
			want:  ownPrefix,
		},
		{name: "env fallback", redis: `[]`, want: globalPrefix},
		{
			name:  "clusters options",
			redis: `[` + clusters + `'default' => [` + clusterNode + `]]]`,
			want:  clustersPrefix,
		},
		{
			name:  "cluster options",
			redis: `[` + clusters + `'default' => [` + clusterNode + `, ` + ownOptions + `]]]`,
			want:  ownPrefix,
		},
	}
}

func TestOpenRedisResolvesThePrefixAsTheConnectorsMergeIt(t *testing.T) {
	t.Parallel()

	for _, test := range prefixCases() {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			proj := redisProject(t, "["+globalOptions+test.redis[1:])
			if got := mustOpenRedis(t, proj).Prefix; got != test.want {
				t.Errorf("prefix = %q, want %q", got, test.want)
			}
		})
	}
}

func TestOpenRedisRefusesConnectionOptionsThatAreNoArray(t *testing.T) {
	t.Parallel()

	_, err := OpenRedis(redisProject(t, `['default' => ['host' => 'a', 'options' => 'x']]`), testConnection)
	if !errors.Is(err, ErrRedisConfig) {
		t.Errorf("OpenRedis with options 'x' = %v, want ErrRedisConfig", err)
	}
}

func TestOpenRedisReadsAServerAsTheConnectorsDo(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		redis string
		want  resp.Target
	}{
		"defaults": {
			redis: `['default' => ['host' => null]]`,
			want:  resp.Target{Network: resp.NetworkTCP, Addr: "127.0.0.1:6379", Username: "", Password: "", DB: 0},
		},
		"url over the settings": { //nolint:gosec // G101: a made-up password the url parsing must decode
			redis: `['default' => ['url' => 'redis://u:p%40ss@10.0.0.5:6380/2', 'host' => 'other', 'database' => 1]]`,
			want:  resp.Target{Network: resp.NetworkTCP, Addr: testServerAddr, Username: "u", Password: "p@ss", DB: 2},
		},
		"url alone": {
			redis: `['default' => 'redis://10.0.0.5?database=3']`,
			want:  resp.Target{Network: resp.NetworkTCP, Addr: "10.0.0.5:6379", Username: "", Password: "", DB: 3},
		},
		"predis socket": {
			redis: `['default' => ['scheme' => 'unix', 'path' => '/run/redis.sock', 'host' => '10.0.0.5']]`,
			want:  resp.Target{Network: resp.NetworkUnix, Addr: "/run/redis.sock", Username: "", Password: "", DB: 0},
		},
		"phpredis socket": {
			redis: `['default' => ['host' => '/run/redis.sock', 'port' => 0, 'password' => ['u', 'p']]]`,
			want:  resp.Target{Network: resp.NetworkUnix, Addr: "/run/redis.sock", Username: "u", Password: "p", DB: 0},
		},
		"tcp scheme on the host": {
			redis: `['default' => ['host' => 'tcp://10.0.0.5', 'port' => 6380]]`,
			want:  resp.Target{Network: resp.NetworkTCP, Addr: testServerAddr, Username: "", Password: "", DB: 0},
		},
	}

	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := primary(t, mustOpenRedis(t, redisProject(t, test.redis))); got != test.want {
				t.Errorf("target = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestOpenRedisReadsREDISURLWithoutAConnection(t *testing.T) {
	t.Parallel()

	proj := laraveltest.Project(t, laraveltest.Files{laravel.DotEnv: "REDIS_URL=redis://10.0.0.5:6380/4\n"})

	want := resp.Target{Network: resp.NetworkTCP, Addr: testServerAddr, Username: "", Password: "", DB: 4}
	if got := primary(t, mustOpenRedis(t, proj)); got != want {
		t.Errorf("target = %+v, want %+v", got, want)
	}
}

func TestOpenRedisTakesThePrefixFromTheURL(t *testing.T) {
	t.Parallel()

	proj := redisProject(t, `['default' => ['url' => 'redis://10.0.0.5?prefix=`+keyPrefix+`']]`)

	if got := mustOpenRedis(t, proj).Prefix; got != keyPrefix {
		t.Errorf("prefix = %q, want %q", got, keyPrefix)
	}
}

func TestOpenRedisTakesAPrefixAsItsClientDoes(t *testing.T) {
	t.Parallel()

	const predisCluster = `'options' => ['cluster' => 'redis'], `

	cases := map[string]struct {
		redis string
		want  string
	}{
		"phpredis '0'": {redis: `['default' => ['host' => 'a', 'prefix' => '0']]`, want: ""},
		"phpredis 0":   {redis: `['default' => ['host' => 'a', 'prefix' => 0]]`, want: ""},
		"phpredis cluster '0'": {
			redis: `['clusters' => ['default' => [` + clusterNode + `, 'options' => ['prefix' => '0']]]]`,
			want:  "",
		},
		"predis '0'": {
			redis: `['client' => 'predis', 'default' => ['host' => 'a', 'prefix' => '0']]`,
			want:  "0",
		},
		"predis false": {
			redis: `['client' => 'predis', 'default' => ['host' => 'a', 'prefix' => false]]`,
			want:  "",
		},
		"predis cluster '0'": {
			redis: `['client' => 'predis', ` + predisCluster + `'clusters' => ['default' => [` + clusterNode +
				`, 'options' => ['prefix' => '0']]]]`,
			want: "0",
		},
	}

	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := mustOpenRedis(t, redisProject(t, test.redis)).Prefix; got != test.want {
				t.Errorf("prefix = %q, want %q", got, test.want)
			}
		})
	}
}

func TestOpenRedisRefusesServersItCannotConnectTo(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"tls scheme":       `['default' => ['scheme' => 'tls', 'host' => 'a']]`,
		"tls host":         `['default' => ['host' => 'tls://a']]`,
		"rediss url":       `['default' => ['url' => 'rediss://a:1']]`,
		"tls driver":       `['default' => ['driver' => 'tls', 'host' => 'a']]`,
		"phpredis context": `['default' => ['host' => 'a', 'context' => ['stream' => ['verify_peer' => false]]]]`,
		"socket sans path": `['default' => ['scheme' => 'unix']]`,
		"database name":    `['default' => ['host' => 'a', 'database' => 'cache']]`,
		"malformed url":    `['default' => ['url' => 'redis://a:port']]`,
	}

	for name, redis := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := OpenRedis(redisProject(t, redis), testConnection)
			if !errors.Is(err, ErrRedisConfig) {
				t.Errorf("OpenRedis = %v, want ErrRedisConfig", err)
			}
		})
	}
}

func TestOpenRedisTakesAConnectionsSettingsFromItsConfigOnly(t *testing.T) {
	t.Parallel()

	proj := laraveltest.Project(t, laraveltest.Files{
		laravel.DotEnv: "REDIS_URL=redis://10.0.0.9:1\nREDIS_USERNAME=env\nREDIS_PASSWORD=secret\nREDIS_DB=2\n",
		databaseConfig: phpReturn + "['redis' => ['default' => ['host' => '10.0.0.5', 'port' => 6380]]];",
	})

	want := resp.Target{Network: resp.NetworkTCP, Addr: testServerAddr, Username: "", Password: "", DB: 0}
	if got := primary(t, mustOpenRedis(t, proj)); got != want {
		t.Errorf("target = %+v, want %+v", got, want)
	}
}
