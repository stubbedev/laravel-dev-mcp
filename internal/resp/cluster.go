package resp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
)

// ClusterSeeds is where and as whom to reach a Redis Cluster: the nodes to
// learn its layout from, and the credentials every node takes.
type ClusterSeeds struct {
	Addrs    []string
	Username string
	Password string
}

// Cluster is a Redis Cluster: it learns which primary serves each hash slot
// with CLUSTER SLOTS, keeps one connection per node, and follows the MOVED
// and ASK redirects of nodes, up to maxRedirects times per call.
type Cluster struct {
	seeds  ClusterSeeds
	ranges []slotRange
	stale  bool
	conns  map[string]*Conn
}

// slotRange is the slots first to last, both included, served by primary.
type slotRange struct {
	first   int
	last    int
	primary string
}

// slotGroup is the commands of one transaction: those whose keys hash to
// slot, by their index among the commands of a call.
type slotGroup struct {
	slot int
	cmds []int
}

// redirect is a node's answer that a command belongs on another node.
type redirect struct {
	kind string
	addr string
}

const (
	// maxRedirects bounds the redirects one call follows, so a cluster
	// whose layout keeps changing fails the call rather than looping.
	maxRedirects = 5
	// slotsEntryLen is a CLUSTER SLOTS entry's first and last slot and its
	// primary; replicas follow.
	slotsEntryLen = 3
	// slotsNodeLen is a CLUSTER SLOTS node's host and port; its id and
	// more follow.
	slotsNodeLen = 2
	// redirectLen is a redirect's kind, slot and address.
	redirectLen = 3
	// unknownEndpoint is the host a node reports for a node it cannot name.
	unknownEndpoint = "?"
)

var (
	errRedirects     = errors.New("redis cluster kept redirecting")
	errSlotUncovered = errors.New("no redis cluster node serves slot")
	errSlotsReply    = errors.New("unexpected CLUSTER SLOTS reply")
	errNoSeeds       = errors.New("redis cluster has no seed nodes")
)

// NewCluster returns the cluster reached through seeds, not connected yet.
func NewCluster(seeds ClusterSeeds) *Cluster {
	return &Cluster{seeds: seeds, ranges: nil, stale: true, conns: map[string]*Conn{}}
}

// Transact runs one transaction per hash slot the commands' keys hash to,
// pipelined in one round trip per primary. A slot that moved is retried on
// its new primary; the commands of a slot being migrated run one by one,
// each on the node that holds its key.
func (c *Cluster) Transact(ctx context.Context, cmds [][]string) ([]any, error) {
	results := make([]any, len(cmds))
	pending := groupBySlot(cmds)

	for attempt := 0; len(pending) > 0; attempt++ {
		if attempt > maxRedirects {
			return nil, fmt.Errorf("%w %d times (%s)", errRedirects, maxRedirects, c)
		}

		var err error

		pending, err = c.round(ctx, cmds, pending, results)
		if err != nil {
			return nil, err
		}
	}

	return results, nil
}

// Primaries learns the cluster's layout afresh and returns each primary that
// serves a slot, ordered by address.
func (c *Cluster) Primaries(ctx context.Context) ([]Target, error) {
	err := c.refresh(ctx)
	if err != nil {
		return nil, err
	}

	addrs := make([]string, 0, len(c.ranges))
	for _, served := range c.ranges {
		addrs = append(addrs, served.primary)
	}

	slices.Sort(addrs)

	targets := make([]Target, 0, len(addrs))
	for _, addr := range slices.Compact(addrs) {
		targets = append(targets, c.node(addr))
	}

	return targets, nil
}

// Close closes the connection to every node.
func (c *Cluster) Close() error {
	errs := make([]error, 0, len(c.conns))
	for _, addr := range slices.Sorted(maps.Keys(c.conns)) {
		errs = append(errs, c.drop(addr))
	}

	return errors.Join(errs...)
}

// Seeds are the nodes the cluster is reached through, and their
// credentials.
func (c *Cluster) Seeds() ClusterSeeds { return c.seeds }

// String names the cluster by its seeds.
func (c *Cluster) String() string {
	return "redis cluster " + strings.Join(c.seeds.Addrs, ",")
}

func groupBySlot(cmds [][]string) []slotGroup {
	var groups []slotGroup

	for index, cmd := range cmds {
		slot := Slot(cmd[1])

		member := slices.IndexFunc(groups, func(group slotGroup) bool { return group.slot == slot })
		if member < 0 {
			groups = append(groups, slotGroup{slot: slot, cmds: nil})
			member = len(groups) - 1
		}

		groups[member].cmds = append(groups[member].cmds, index)
	}

	return groups
}

// round sends every pending group to the primary of its slot and returns the
// groups to send again because their slot moved.
func (c *Cluster) round(ctx context.Context, cmds [][]string, pending []slotGroup, results []any) ([]slotGroup, error) {
	byNode := map[string][]slotGroup{}
	order := []string{}

	for _, group := range pending {
		addr, err := c.owner(ctx, group.slot)
		if err != nil {
			return nil, err
		}

		if _, seen := byNode[addr]; !seen {
			order = append(order, addr)
		}

		byNode[addr] = append(byNode[addr], group)
	}

	var moved []slotGroup

	for _, addr := range order {
		again, err := c.send(ctx, addr, cmds, byNode[addr], results)
		if err != nil {
			return nil, err
		}

		moved = append(moved, again...)
	}

	return moved, nil
}

func (c *Cluster) send(
	ctx context.Context,
	addr string,
	cmds [][]string,
	groups []slotGroup,
	results []any,
) ([]slotGroup, error) {
	wire := make([][]string, 0, len(cmds)+len(groups)*transactionCmds)

	for _, group := range groups {
		wire = append(wire, transaction(pick(cmds, group.cmds))...)
	}

	replies, err := c.do(ctx, addr, wire)
	if err != nil {
		return nil, err
	}

	var moved []slotGroup

	for _, group := range groups {
		chunk := replies[:len(group.cmds)+transactionCmds]
		replies = replies[len(chunk):]

		values, sent, err := outcome(chunk, addr)
		if err != nil {
			return nil, fmt.Errorf("redis transaction (%s): %w", addr, err)
		}

		switch {
		case sent == nil:
			scatter(results, group.cmds, values)
		case sent.kind == RedirectMoved:
			c.stale = true

			moved = append(moved, group)
		default:
			err = c.oneByOne(ctx, cmds, group.cmds, results)
			if err != nil {
				return nil, err
			}
		}
	}

	return moved, nil
}

// outcome reads one transaction's replies: its results, or the redirect a
// node answered one of its commands with.
func outcome(replies []Reply, addr string) ([]any, *redirect, error) {
	for _, reply := range replies {
		if sent, isRedirect := parseRedirect(reply.Err, addr); isRedirect {
			return nil, &sent, nil
		}
	}

	results, err := execResults(replies, len(replies)-transactionCmds)

	return results, nil, err
}

// oneByOne runs the commands at indices on their own, as a slot being
// migrated serves some keys on its old primary and others on its new one.
func (c *Cluster) oneByOne(ctx context.Context, cmds [][]string, indices []int, results []any) error {
	for _, index := range indices {
		value, err := c.single(ctx, cmds[index])
		if err != nil {
			return err
		}

		results[index] = value
	}

	return nil
}

func (c *Cluster) single(ctx context.Context, cmd []string) (any, error) {
	var asked string

	for range maxRedirects + 1 {
		addr, wire := asked, [][]string{{CommandAsking}, cmd}
		if asked == "" {
			owner, err := c.owner(ctx, Slot(cmd[1]))
			if err != nil {
				return nil, err
			}

			addr, wire = owner, [][]string{cmd}
		}

		replies, err := c.do(ctx, addr, wire)
		if err != nil {
			return nil, err
		}

		reply := replies[len(replies)-1]

		sent, isRedirect := parseRedirect(reply.Err, addr)
		if !isRedirect {
			return reply.Value, reply.Err
		}

		asked = ""
		if sent.kind == RedirectAsk {
			asked = sent.addr
		} else {
			c.stale = true
		}
	}

	return nil, fmt.Errorf("%w %d times (%s): %s", errRedirects, maxRedirects, c, strings.Join(cmd, " "))
}

// do pipelines cmds to the node at addr. A connection that breaks is closed
// and the layout learnt again on the next call, as the node may be gone.
func (c *Cluster) do(ctx context.Context, addr string, cmds [][]string) ([]Reply, error) {
	conn, err := c.conn(ctx, addr)
	if err != nil {
		return nil, err
	}

	replies, err := conn.Do(ctx, cmds...)
	if err != nil {
		c.stale = true

		return nil, errors.Join(fmt.Errorf("redis cluster node %s: %w", addr, err), c.drop(addr))
	}

	return replies, nil
}

func (c *Cluster) conn(ctx context.Context, addr string) (*Conn, error) {
	if conn, open := c.conns[addr]; open {
		return conn, nil
	}

	conn, err := Dial(ctx, c.node(addr))
	if err != nil {
		c.stale = true

		return nil, err
	}

	c.conns[addr] = conn

	return conn, nil
}

func (c *Cluster) drop(addr string) error {
	conn, open := c.conns[addr]
	if !open {
		return nil
	}

	delete(c.conns, addr)

	return conn.Close()
}

func (c *Cluster) node(addr string) Target {
	return Target{Network: NetworkTCP, Addr: addr, Username: c.seeds.Username, Password: c.seeds.Password, DB: 0}
}

func (c *Cluster) owner(ctx context.Context, slot int) (string, error) {
	if c.stale {
		err := c.refresh(ctx)
		if err != nil {
			return "", err
		}
	}

	served, found := slices.BinarySearchFunc(c.ranges, slot, func(served slotRange, slot int) int {
		switch {
		case served.last < slot:
			return -1
		case served.first > slot:
			return 1
		default:
			return 0
		}
	})
	if !found {
		return "", fmt.Errorf("%w %d (%s)", errSlotUncovered, slot, c)
	}

	return c.ranges[served].primary, nil
}

// refresh learns the layout from the first node that tells it: a primary it
// knows, else a seed.
func (c *Cluster) refresh(ctx context.Context) error {
	candidates := make([]string, 0, len(c.ranges)+len(c.seeds.Addrs))
	for _, served := range c.ranges {
		candidates = append(candidates, served.primary)
	}

	candidates = append(candidates, c.seeds.Addrs...)
	if len(candidates) == 0 {
		return errNoSeeds
	}

	errs := make([]error, 0, len(candidates))

	for _, addr := range uniqueInOrder(candidates) {
		ranges, err := c.slotsOf(ctx, addr)
		if err == nil {
			c.ranges, c.stale = ranges, false

			return nil
		}

		errs = append(errs, err)
	}

	return fmt.Errorf("learn the layout of the %s: %w", c, errors.Join(errs...))
}

func (c *Cluster) slotsOf(ctx context.Context, addr string) ([]slotRange, error) {
	replies, err := c.do(ctx, addr, [][]string{{CommandCluster, ClusterSlots}})
	if err != nil {
		return nil, err
	}

	if replies[0].Err != nil {
		return nil, fmt.Errorf("%s %s (%s): %w", CommandCluster, ClusterSlots, addr, replies[0].Err)
	}

	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("redis cluster node address %q: %w", addr, err)
	}

	return parseSlots(replies[0].Value, host)
}

// parseSlots reads a CLUSTER SLOTS reply into ranges ordered by slot. A
// primary reported with an empty host is on host, the node that replied.
func parseSlots(reply any, host string) ([]slotRange, error) {
	entries, isArray := reply.([]any)
	if !isArray {
		return nil, fmt.Errorf("%w: %v", errSlotsReply, reply)
	}

	ranges := make([]slotRange, 0, len(entries))

	for _, entry := range entries {
		served, err := parseSlotRange(entry, host)
		if err != nil {
			return nil, err
		}

		ranges = append(ranges, served)
	}

	slices.SortFunc(ranges, func(a, b slotRange) int { return cmp.Compare(a.first, b.first) })

	return ranges, nil
}

func parseSlotRange(entry any, host string) (slotRange, error) {
	fields, isArray := entry.([]any)
	if !isArray || len(fields) < slotsEntryLen {
		return slotRange{}, fmt.Errorf("%w: entry %v", errSlotsReply, entry)
	}

	first, isFirst := fields[0].(int64)
	last, isLast := fields[1].(int64)
	node, isNode := fields[2].([]any)

	if !isFirst || !isLast || !isNode || len(node) < slotsNodeLen {
		return slotRange{}, fmt.Errorf("%w: entry %v", errSlotsReply, entry)
	}

	nodeHost, isHost := node[0].(string)
	port, isPort := node[1].(int64)

	if !isHost || !isPort || nodeHost == unknownEndpoint {
		return slotRange{}, fmt.Errorf("%w: primary %v", errSlotsReply, node)
	}

	primary := net.JoinHostPort(cmp.Or(nodeHost, host), strconv.FormatInt(port, 10))

	return slotRange{first: int(first), last: int(last), primary: primary}, nil
}

// parseRedirect reads a MOVED or ASK error reply. A redirect to an address
// without a host names the host of from, the node that sent it.
func parseRedirect(err error, from string) (redirect, bool) {
	replyErr, isReply := errors.AsType[*ReplyError](err)
	if !isReply {
		return redirect{kind: "", addr: ""}, false
	}

	fields := strings.Fields(replyErr.Message)
	if len(fields) != redirectLen || (fields[0] != RedirectMoved && fields[0] != RedirectAsk) {
		return redirect{kind: "", addr: ""}, false
	}

	host, port, splitErr := net.SplitHostPort(fields[2])
	if splitErr != nil {
		return redirect{kind: "", addr: ""}, false
	}

	if host == "" {
		host, _, _ = net.SplitHostPort(from)
	}

	return redirect{kind: fields[0], addr: net.JoinHostPort(host, port)}, true
}

func pick(cmds [][]string, indices []int) [][]string {
	picked := make([][]string, len(indices))
	for i, index := range indices {
		picked[i] = cmds[index]
	}

	return picked
}

func scatter(results []any, indices []int, values []any) {
	for i, index := range indices {
		results[index] = values[i]
	}
}

func uniqueInOrder(items []string) []string {
	unique := make([]string, 0, len(items))
	for _, item := range items {
		if !slices.Contains(unique, item) {
			unique = append(unique, item)
		}
	}

	return unique
}
