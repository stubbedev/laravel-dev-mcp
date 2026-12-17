package queue

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/resp"
	"github.com/stubbedev/laraveld/internal/resp/resptest"
)

const testClusterNodes = 3

func redisClusterProject(t *testing.T, seeds []string, prefix, retryAfter string) *laravel.Project {
	t.Helper()

	nodes := make([]string, len(seeds))

	for index, seed := range seeds {
		host, port, err := net.SplitHostPort(seed)
		if err != nil {
			t.Fatalf("redis cluster seed %q: %v", seed, err)
		}

		nodes[index] = fmt.Sprintf(`['host' => '%s', 'port' => '%s']`, host, port)
	}

	return newProject(
		t,
		`['connections' => ['redis' => ['driver' => 'redis', 'connection' => 'default', 'retry_after' => `+retryAfter+`]]]`,
		`['redis' => ['client' => 'phpredis', 'options' => ['cluster' => 'redis', 'prefix' => '`+prefix+`'], `+
			`'clusters' => ['default' => [`+strings.Join(nodes, ", ")+`]]]]`,
	)
}

func clusterWake(t *testing.T, project *laravel.Project, queues []string) wakeRun {
	t.Helper()

	conn, err := LoadConnection(project, testRedisConn)
	if err != nil {
		t.Fatal(err)
	}

	return runWake(t, clock.System{}, testClaims(t, t.TempDir(), os.Getpid()), func(deps WakeDeps) *Wake {
		wake, ok := NewWake(project, conn, queues, deps)
		if !ok {
			t.Fatalf("NewWake(%s) = false, want a wake", testRedisConn)
		}

		return wake
	})
}

// queuesOnTwoNodes are two queues whose lists are on different nodes.
func queuesOnTwoNodes(cluster *resptest.Cluster) []string {
	first := testQueue

	for index := 0; ; index++ {
		other := fmt.Sprintf("q%d", index)
		if cluster.Owner(redisList(other)) != cluster.Owner(redisList(first)) {
			return []string{first, other}
		}
	}
}

func TestRedisClusterDepthsReadEverySlotOncePerNode(t *testing.T) {
	t.Parallel()

	cluster := resptest.StartCluster(t, testClusterNodes)
	list := redisList(testQueue)
	cluster.RPush(list, "ready-1", "ready-2")
	cluster.ZAdd(list+redisDelayedSuffix, at(-5), "due")
	cluster.ZAdd(list+redisDelayedSuffix, at(60), "future")
	cluster.ZAdd(list+redisReservedSuffix, at(30), "in-flight")
	cluster.RPush(redisList(testHashTagged), "tagged")

	probe := newTestProbe(t, redisClusterProject(t, cluster.Seeds(), testRedisPrefix, "90"), testRedisConn)
	want := []Depth{
		{Queue: testEmptyQueue, Pending: 0, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
		{Queue: testQueue, Pending: 3, Reserved: 1, Delayed: 1, NextDue: testTime().Add(time.Minute).UTC()},
		{Queue: testHashTagged, Pending: 1, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
	}

	wantDepths(t, probe, []string{testEmptyQueue, testQueue, testHashTagged}, want)

	before := cluster.RoundTrips()

	wantDepths(t, probe, []string{testEmptyQueue, testQueue, testHashTagged}, want)

	if got := cluster.RoundTrips() - before; got > testClusterNodes {
		t.Errorf("round trips of one read = %d, want at most one per node, %d", got, testClusterNodes)
	}
}

func TestRedisClusterWakeHearsEveryPrimaryAndRestoresEach(t *testing.T) {
	t.Parallel()

	cluster := resptest.StartCluster(t, testClusterNodes)
	queues := queuesOnTwoNodes(cluster)

	run := clusterWake(t, redisClusterProject(t, cluster.Seeds(), testRedisPrefix, "90"), queues)
	run.wantWake(t, queues)

	raised := resptest.KeyspaceEvents(resp.EventsKeyspace + classFlags)

	for node := range testClusterNodes {
		if got := cluster.Node(node).Config(resp.NotifyKeyspaceEvents); got != raised {
			t.Errorf("node %d: %s = %q, want %q", node, resp.NotifyKeyspaceEvents, got, raised)
		}
	}

	for _, queue := range queues {
		cluster.RPush(redisList(queue), "job")
		run.wantWake(t, []string{queue})
	}

	run.stop(t)

	for node := range testClusterNodes {
		run.wantReleased(t, "restored")

		if got := cluster.Node(node).Config(resp.NotifyKeyspaceEvents); got != "" {
			t.Errorf("node %d: %s = %q after the wake ended, want it restored to %q",
				node, resp.NotifyKeyspaceEvents, got, "")
		}
	}
}

func TestRedisClusterConfigTheProbeCannotUseFailsLoudly(t *testing.T) {
	t.Parallel()

	project := newProject(
		t,
		`['connections' => ['redis' => ['driver' => 'redis', 'connection' => 'default']]]`,
		`['redis' => ['client' => 'predis', 'clusters' => ['default' => [['host' => '127.0.0.1', 'port' => 1]]]]]`,
	)

	_, err := newTestProbe(t, project, testRedisConn).Depths(t.Context(), []string{testQueue}, testTime())
	if err == nil || !strings.Contains(err.Error(), "predis") {
		t.Errorf("Depths on a predis-sharded cluster = %v, want an error naming predis's sharding", err)
	}
}

const (
	redisClusterAddrsEnv = "LARAVELD_TEST_REDIS_CLUSTER_ADDRS"
	cmdRPush             = "RPUSH"
	cmdZAdd              = "ZADD"
)

type redisClusterServer struct {
	store  *resp.Cluster
	seeds  []string
	prefix string
	keys   []string
}

func startRedisClusterServer(t *testing.T) *redisClusterServer {
	t.Helper()

	seeds := strings.Split(envOrSkip(t, redisClusterAddrsEnv), ",")
	server := &redisClusterServer{
		store:  resp.NewCluster(resp.ClusterSeeds{Addrs: seeds, Username: "", Password: ""}),
		seeds:  seeds,
		prefix: fmt.Sprintf(redisPrefixPattern, rand.Text()),
		keys:   nil,
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()

		dels := make([][]string, len(server.keys))
		for i, key := range server.keys {
			dels[i] = []string{cmdDel, key}
		}

		_, err := server.store.Transact(ctx, dels)
		if err != nil {
			t.Errorf("delete the test's keys: %v", err)
		}

		_ = server.store.Close()
	})

	return server
}

func (s *redisClusterServer) write(t *testing.T, cmd ...string) {
	t.Helper()

	s.keys = append(s.keys, cmd[1])

	_, err := s.store.Transact(t.Context(), [][]string{cmd})
	if err != nil {
		t.Fatalf("%s: %v", strings.Join(cmd, " "), err)
	}
}

func (s *redisClusterServer) primaries(t *testing.T) []resp.Target {
	t.Helper()

	primaries, err := s.store.Primaries(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	return primaries
}

func keyspaceEventsOn(t *testing.T, target resp.Target) string {
	t.Helper()

	setting := &keyspaceSetting{target: target, conn: nil}
	defer func() { _ = setting.Close() }()

	value, err := setting.Get(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	return value
}

func (s *redisClusterServer) clearKeyspaceEvents(t *testing.T) {
	t.Helper()

	for _, target := range s.primaries(t) {
		setting := &keyspaceSetting{target: target, conn: nil}

		original, err := setting.Get(t.Context())
		if err == nil {
			err = setting.Set(t.Context(), "")
		}

		_ = setting.Close()

		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), testWait)
			defer cancel()

			restore := &keyspaceSetting{target: target, conn: nil}
			defer func() { _ = restore.Close() }()

			err := restore.Set(ctx, original)
			if err != nil {
				t.Errorf("restore %s on %s: %v", resp.NotifyKeyspaceEvents, target.Addr, err)
			}
		})
	}
}

//nolint:paralleltest // sets the cluster-wide notify-keyspace-events
func TestRedisClusterServerDepthsAndWake(t *testing.T) {
	server := startRedisClusterServer(t)
	server.clearKeyspaceEvents(t)

	keys := RedisKeys{prefix: server.prefix}
	server.write(t, cmdRPush, keys.List(testQueue), laravelJob(), laravelJob())
	server.write(t, cmdZAdd, keys.Delayed(testQueue), score(60), laravelJob())
	server.write(t, cmdRPush, keys.List(testHashTagged), laravelJob())

	project := redisClusterProject(t, server.seeds, server.prefix, "90")

	wantDepths(t, newTestProbe(t, project, testRedisConn), []string{testQueue, testHashTagged}, []Depth{
		{Queue: testQueue, Pending: 2, Reserved: 0, Delayed: 1, NextDue: testTime().Add(time.Minute).UTC()},
		{Queue: testHashTagged, Pending: 1, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
	})

	run := clusterWake(t, project, watchedQueues())
	run.wantWake(t, watchedQueues())

	for _, queue := range watchedQueues() {
		server.write(t, cmdRPush, keys.List(queue), laravelJob())
		run.wantWake(t, []string{queue})
	}

	run.stop(t)

	for _, target := range server.primaries(t) {
		if got := keyspaceEventsOn(t, target); got != "" {
			t.Errorf("%s on %s = %q after the wake ended, want it restored to %q",
				resp.NotifyKeyspaceEvents, target.Addr, got, "")
		}
	}
}
