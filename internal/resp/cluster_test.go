package resp_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/stubbedev/laraveld/internal/resp"
	"github.com/stubbedev/laraveld/internal/resp/resptest"
)

const clusterNodes = 3

func openCluster(t *testing.T, cluster *resptest.Cluster) *resp.Cluster {
	t.Helper()

	store := resp.NewCluster(resp.ClusterSeeds{Addrs: cluster.Seeds()[:1], Username: "", Password: ""})

	t.Cleanup(func() { _ = store.Close() })

	return store
}

// keysOnEveryNode are keys whose slots lie on each node of a cluster of
// clusterNodes nodes, two per node and with different hash tags.
func keysOnEveryNode(t *testing.T, cluster *resptest.Cluster) []string {
	t.Helper()

	perNode := map[*resptest.Server][]string{}

	var keys []string

	for index := 0; len(keys) < 2*clusterNodes; index++ {
		key := fmt.Sprintf("queues:{q%d}", index)

		owner := cluster.Owner(key)
		if len(perNode[owner]) < 2 {
			perNode[owner] = append(perNode[owner], key)
			keys = append(keys, key)
		}
	}

	return keys
}

func lengths(keys []string) [][]string {
	cmds := make([][]string, len(keys))
	for i, key := range keys {
		cmds[i] = []string{resp.CommandLLen, key}
	}

	return cmds
}

func wantLengths(t *testing.T, store resp.Store, keys []string, want []any) {
	t.Helper()

	got, err := store.Transact(t.Context(), lengths(keys))
	if err != nil {
		t.Fatalf("Transact: %v", err)
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("Transact = %v, want %v", got, want)
	}
}

func pushEach(cluster *resptest.Cluster, keys []string) []any {
	want := make([]any, len(keys))
	for i, key := range keys {
		for range i + 1 {
			cluster.RPush(key, "job")
		}

		want[i] = int64(i + 1)
	}

	return want
}

func TestClusterTransactsPerSlotInOneRoundTripPerNode(t *testing.T) {
	t.Parallel()

	cluster := resptest.StartCluster(t, clusterNodes)
	keys := keysOnEveryNode(t, cluster)
	want := pushEach(cluster, keys)
	store := openCluster(t, cluster)

	wantLengths(t, store, keys, want)

	before := cluster.RoundTrips()

	wantLengths(t, store, keys, want)

	if got := cluster.RoundTrips() - before; got != clusterNodes {
		t.Errorf("round trips of a known layout = %d, want one per node, %d", got, clusterNodes)
	}
}

func TestClusterFollowsAMovedSlot(t *testing.T) {
	t.Parallel()

	cluster := resptest.StartCluster(t, clusterNodes)
	keys := keysOnEveryNode(t, cluster)
	want := pushEach(cluster, keys)
	store := openCluster(t, cluster)

	wantLengths(t, store, keys, want)

	cluster.Move(resp.Slot(keys[0]), clusterNodes-1)

	wantLengths(t, store, keys, want)
}

func TestClusterFollowsAskForAKeyAlreadyMigrated(t *testing.T) {
	t.Parallel()

	cluster := resptest.StartCluster(t, clusterNodes)
	migrated, staying := "queues:{same}", "queues:{same}:delayed"
	cluster.RPush(migrated, "a", "b")
	cluster.RPush(staying, "c")

	store := openCluster(t, cluster)
	wantLengths(t, store, []string{migrated, staying}, []any{int64(2), int64(1)})

	cluster.Migrate(resp.Slot(migrated), (slices.Index(cluster.Seeds(), cluster.Owner(migrated).Addr())+1)%clusterNodes)
	cluster.MigrateKey(migrated)

	wantLengths(t, store, []string{migrated, staying}, []any{int64(2), int64(1)})
}

func TestClusterGivesUpOnEndlessRedirects(t *testing.T) {
	t.Parallel()

	cluster := resptest.StartCluster(t, clusterNodes)
	key := "queues:{loop}"
	store := openCluster(t, cluster)

	owner := slices.Index(cluster.Seeds(), cluster.Owner(key).Addr())
	cluster.MoveUnannounced(resp.Slot(key), (owner+1)%clusterNodes)

	_, err := store.Transact(t.Context(), lengths([]string{key}))
	if err == nil {
		t.Fatal("Transact under endless redirects succeeded, want an error")
	}
}

func TestClusterPrimariesAreEveryNodeServingSlots(t *testing.T) {
	t.Parallel()

	cluster := resptest.StartCluster(t, clusterNodes)
	store := openCluster(t, cluster)

	targets, err := store.Primaries(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	addrs := make([]string, len(targets))
	for i, target := range targets {
		addrs[i] = target.Addr
	}

	if want := slices.Sorted(slices.Values(cluster.Seeds())); !slices.Equal(addrs, want) {
		t.Errorf("Primaries = %v, want %v", addrs, want)
	}
}

func TestClusterReportsAnErrorReply(t *testing.T) {
	t.Parallel()

	cluster := resptest.StartCluster(t, clusterNodes)
	cluster.Owner("text").Set("text", "value")

	store := openCluster(t, cluster)

	_, err := store.Transact(t.Context(), lengths([]string{"text"}))
	if _, isReply := errors.AsType[*resp.ReplyError](err); !isReply {
		t.Errorf("Transact of LLEN on a string = %v, want the WRONGTYPE reply", err)
	}
}

func TestStandaloneTransactsEverythingInOneRoundTrip(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.RPush("a", "1")
	srv.RPush("{b}", "1", "2")

	store := resp.NewStandalone(testTarget(srv))

	t.Cleanup(func() { _ = store.Close() })

	wantLengths(t, store, []string{"a", "{b}"}, []any{int64(1), int64(2)})

	if got := srv.RoundTrips(); got != 1 {
		t.Errorf("round trips = %d, want 1", got)
	}
}

func TestStandaloneRedialsOnlyWhenItsConnectionBreaks(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.Set("text", "value")
	srv.RPush("a", "1")

	store := resp.NewStandalone(testTarget(srv))

	t.Cleanup(func() { _ = store.Close() })

	wantLengths(t, store, []string{"a"}, []any{int64(1)})

	_, err := store.Transact(t.Context(), lengths([]string{"text"}))
	if _, isReply := errors.AsType[*resp.ReplyError](err); !isReply {
		t.Fatalf("Transact of LLEN on a string = %v, want the WRONGTYPE reply", err)
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = store.Transact(cancelled, lengths([]string{"a"}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Transact with a cancelled context = %v, want context.Canceled", err)
	}

	wantLengths(t, store, []string{"a"}, []any{int64(1)})

	if accepted := srv.Accepted(); accepted != 1 {
		t.Errorf("%d connections, want 1: an error reply and a cancelled call leave it usable", accepted)
	}

	srv.DropConnections()

	wantLengths(t, store, []string{"a"}, []any{int64(1)})

	if accepted := srv.Accepted(); accepted != 2 {
		t.Errorf("%d connections after the server dropped them, want 2: one redial", accepted)
	}
}

func TestDBSizeAndScanReadEveryPrimaryOfACluster(t *testing.T) {
	t.Parallel()

	cluster := resptest.StartCluster(t, clusterNodes)
	keys := keysOnEveryNode(t, cluster)

	for _, key := range keys {
		cluster.Set(key, key)
	}

	cluster.Set("other", "other")

	store := openCluster(t, cluster)

	size, err := resp.DBSize(t.Context(), store)
	if err != nil || size != int64(len(keys)+1) {
		t.Errorf("DBSize = %d, %v; want %d", size, err, len(keys)+1)
	}

	found, err := resp.Scan(t.Context(), store, "queues:*", len(keys)+1)
	if err != nil || !reflect.DeepEqual(slices.Sorted(slices.Values(found)), slices.Sorted(slices.Values(keys))) {
		t.Errorf("Scan = %v, %v; want %v", found, err, keys)
	}

	found, err = resp.Scan(t.Context(), store, "queues:*", 1)
	if err != nil || len(found) != 1 {
		t.Errorf("Scan up to 1 key = %v, %v; want one key", found, err)
	}
}
