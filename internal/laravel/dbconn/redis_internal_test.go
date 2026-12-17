package dbconn

import (
	"errors"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/resp"
)

func mustOpenRedis(t *testing.T, proj *laravel.Project, connection string) Redis {
	t.Helper()

	redis, err := OpenRedis(proj, connection)
	if err != nil {
		t.Fatalf("OpenRedis(%s): %v", connection, err)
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

	target := primary(t, mustOpenRedis(t, proj, "default"))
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
			if got := mustOpenRedis(t, proj, "default").Prefix; got != test.want {
				t.Errorf("prefix = %q, want %q", got, test.want)
			}
		})
	}
}

func TestOpenRedisRefusesConnectionOptionsThatAreNoArray(t *testing.T) {
	t.Parallel()

	_, err := OpenRedis(redisProject(t, `['default' => ['host' => 'a', 'options' => 'x']]`), "default")
	if !errors.Is(err, ErrRedisConfig) {
		t.Errorf("OpenRedis with options 'x' = %v, want ErrRedisConfig", err)
	}
}
