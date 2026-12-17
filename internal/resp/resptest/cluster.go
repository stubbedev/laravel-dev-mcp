package resptest

import (
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stubbedev/laraveld/internal/resp"
)

// Cluster is a running fake Redis Cluster: servers that split the hash slots
// between them, answer CLUSTER SLOTS, and redirect a command on a key of a
// slot they do not serve with MOVED, or with ASK while the slot is being
// migrated and the key has moved already. Its methods are safe for
// concurrent use.
type Cluster struct {
	state *clusterState
}

// clusterState is the layout every node of a cluster shares: the node that
// serves each slot, the node it announces in CLUSTER SLOTS, and the slots
// being migrated with the node each goes to.
type clusterState struct {
	mu        sync.Mutex
	nodes     []*Server
	owner     []int
	announced []int
	migrating map[int]int
}

const (
	notMigrating        = -1
	replyClusterOff     = "-ERR This instance has cluster support disabled" + crlf
	clusterSlotsNodeLen = 3
)

// StartCluster runs a cluster of nodes servers, each serving an equal share
// of the slots in order, until the test ends.
func StartCluster(tb testing.TB, nodes int) *Cluster {
	tb.Helper()

	state := &clusterState{
		mu:        sync.Mutex{},
		nodes:     make([]*Server, nodes),
		owner:     make([]int, resp.Slots),
		announced: make([]int, resp.Slots),
		migrating: map[int]int{},
	}

	for node := range state.nodes {
		state.nodes[node] = startNode(tb, state, node)
	}

	for slot := range resp.Slots {
		state.owner[slot] = slot * nodes / resp.Slots
		state.announced[slot] = state.owner[slot]
	}

	return &Cluster{state: state}
}

// Seeds are the addresses of every node.
func (c *Cluster) Seeds() []string {
	addrs := make([]string, len(c.state.nodes))
	for node, srv := range c.state.nodes {
		addrs[node] = srv.Addr()
	}

	return addrs
}

// Node is the node numbered node, from 0.
func (c *Cluster) Node(node int) *Server { return c.state.nodes[node] }

// Owner is the node that serves key's slot.
func (c *Cluster) Owner(key string) *Server {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	return c.state.nodes[c.state.owner[resp.Slot(key)]]
}

// RPush appends values to a list on the node that serves key.
func (c *Cluster) RPush(key string, values ...string) { c.Owner(key).RPush(key, values...) }

// ZAdd adds member to a sorted set with score on the node that serves key.
func (c *Cluster) ZAdd(key string, score float64, member string) {
	c.Owner(key).ZAdd(key, score, member)
}

// RoundTrips counts the round trips every node answered.
func (c *Cluster) RoundTrips() int {
	total := 0
	for _, srv := range c.state.nodes {
		total += srv.RoundTrips()
	}

	return total
}

// Move hands slot and its keys to the node numbered node, as a finished
// resharding does.
func (c *Cluster) Move(slot, node int) {
	c.state.mu.Lock()
	from := c.state.nodes[c.state.owner[slot]]
	c.state.owner[slot], c.state.announced[slot] = node, node
	delete(c.state.migrating, slot)
	c.state.mu.Unlock()

	for _, key := range from.slotKeys(slot) {
		moveKey(from, c.state.nodes[node], key)
	}
}

// MoveUnannounced makes the node numbered node serve slot while CLUSTER SLOTS
// still names its old node, so a client that follows the layout it is told
// is redirected again and again.
func (c *Cluster) MoveUnannounced(slot, node int) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	c.state.owner[slot] = node
}

// Migrate starts moving slot to the node numbered node: its keys stay where
// they are until MigrateKey moves them.
func (c *Cluster) Migrate(slot, node int) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	c.state.migrating[slot] = node
}

// MigrateKey moves key of a slot being migrated to the node it goes to.
func (c *Cluster) MigrateKey(key string) {
	slot := resp.Slot(key)

	c.state.mu.Lock()
	from, to := c.state.nodes[c.state.owner[slot]], c.state.nodes[c.state.migrating[slot]]
	c.state.mu.Unlock()

	moveKey(from, to, key)
}

func (s *Server) redirect(args []string, asking bool) string {
	cmd, known := s.commands[strings.ToUpper(args[0])]
	if s.cluster == nil || !known || !cmd.keyed || len(args) <= keyArg {
		return ""
	}

	key := args[keyArg]
	held := s.holds(key)

	return s.cluster.redirect(s.node, key, held, asking)
}

func (s *Server) holds(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.dbs[0].kindOf(key) != kindNone
}

func (s *Server) slotKeys(slot int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	db := s.dbs[0]
	keys := slices.Concat(slices.Collect(maps.Keys(db.strs)), slices.Collect(maps.Keys(db.lists)),
		slices.Collect(maps.Keys(db.zsets)))

	return slices.DeleteFunc(keys, func(key string) bool { return resp.Slot(key) != slot })
}

func moveKey(from, dest *Server, key string) {
	from.mu.Lock()
	source := from.dbs[0]
	str, isStr := source.strs[key]
	list, isList := source.lists[key]
	zset, isZSet := source.zsets[key]

	delete(source.strs, key)
	delete(source.lists, key)
	delete(source.zsets, key)
	from.mu.Unlock()

	dest.mu.Lock()
	defer dest.mu.Unlock()

	if isStr {
		dest.dbs[0].strs[key] = str
	}

	if isList {
		dest.dbs[0].lists[key] = list
	}

	if isZSet {
		dest.dbs[0].zsets[key] = zset
	}
}

func (c *clusterState) redirect(node int, key string, held, asking bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()

	slot := resp.Slot(key)
	owner := c.owner[slot]

	target, migrating := c.migrating[slot]
	if !migrating {
		target = notMigrating
	}

	switch {
	case owner == node && (held || target == notMigrating):
		return ""
	case owner == node:
		return c.redirectTo(resp.RedirectAsk, slot, target)
	case target == node && asking:
		return ""
	default:
		return c.redirectTo(resp.RedirectMoved, slot, owner)
	}
}

func (c *clusterState) redirectTo(kind string, slot, node int) string {
	return fmt.Sprintf("-%s %d %s%s", kind, slot, c.nodes[node].Addr(), crlf)
}

func (d *database) clusterCmd(args []string) string {
	if d.srv.cluster == nil {
		return replyClusterOff
	}

	if strings.ToUpper(args[0]) != resp.ClusterSlots {
		return errReply(syntaxError)
	}

	return d.srv.cluster.slots()
}

func (c *clusterState) slots() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	var entries []string

	for first := 0; first < resp.Slots; {
		last := first
		for last+1 < resp.Slots && c.announced[last+1] == c.announced[first] {
			last++
		}

		entries = append(entries, array(integer(first), integer(last), c.nodeEntry(c.announced[first])))
		first = last + 1
	}

	return array(entries...)
}

func (c *clusterState) nodeEntry(node int) string {
	host, port, _ := net.SplitHostPort(c.nodes[node].Addr())
	portNumber, _ := strconv.Atoi(port)

	fields := make([]string, 0, clusterSlotsNodeLen)
	fields = append(fields, bulk(host), integer(portNumber), bulk("node-"+strconv.Itoa(node)))

	return array(fields...)
}
