// Package resptest is an in-process Redis for tests: a RESP2 server on a
// loopback port that keeps strings, lists and sorted sets in memory, answers
// the commands the project's Redis client sends in each of its databases,
// numbered from 0 and chosen with SELECT, and publishes keyspace notifications
// on each database's channels to pattern subscribers as notify-keyspace-events
// asks.
package resptest

import (
	"bufio"
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stubbedev/laraveld/internal/resp"
	"github.com/stubbedev/laraveld/internal/testnet"
)

// Server is a running fake Redis. Its methods are safe for concurrent use.
type Server struct {
	listener net.Listener
	commands map[string]command

	mu         sync.Mutex
	dbs        []*database
	conns      map[net.Conn]struct{}
	accepted   int
	subs       map[net.Conn][]string
	config     map[string]string
	refuseSet  bool
	refuseInfo bool
	roundTrips int
	cluster    *clusterState
	node       int
	runID      string
}

// database is one numbered keyspace of the server.
type database struct {
	srv   *Server
	index int
	strs  map[string]string
	lists map[string][]string
	zsets map[string]map[string]float64
}

// DB is one of the server's databases, as SELECT picks it.
type DB struct {
	srv *Server
	db  *database
}

type handler func(db *database, args []string) string

type command struct {
	handle  handler
	minArgs int
	maxArgs int
	keyed   bool
}

const (
	crlf           = "\r\n"
	replyOK        = "+OK" + crlf
	replyQueued    = "+QUEUED" + crlf
	replyNil       = "$-1" + crlf
	replyWrongType = "-WRONGTYPE Operation against a key holding the wrong kind of value" + crlf
	// databases is how many databases the server has, numbered from 0, as
	// Redis's default databases setting.
	databases      = 16
	keyArg         = 1
	keyValueArgs   = 2
	keyRangeArgs   = 3
	limitArgs      = 3
	replyExecAbort = "-EXECABORT Transaction discarded because of previous errors." + crlf
	exclusivePre   = "("
	syntaxError    = "syntax error"
	dbOutOfRange   = "DB index is out of range"
	// scanArgs are SCAN's cursor, MATCH and its pattern, COUNT and its
	// hint, which the server answers in one step from cursor scanStart.
	scanArgs  = 5
	scanStart = "0"
	// ttlMissing and ttlPersistent are TTL's replies for a key that does
	// not exist and one without an expiry, the only kinds the server keeps.
	ttlMissing    = -2
	ttlPersistent = -1
	// socketRoot is where StartUnix makes its socket: short enough on every
	// system for the unix socket path limit.
	socketRoot = "/tmp"
	// allClasses are the classes resp.EventsAllClasses stands for, and
	// classOrder and keyOrder every flag of resp.NotifyKeyspaceEvents, in
	// the order Redis spells them.
	allClasses = resp.EventsGeneric + resp.EventsString + resp.EventsList + "sh" + resp.EventsZSet + "xetd"
	classOrder = allClasses + "n"
	keyOrder   = resp.EventsKeyspace + "Em"
)

var (
	errBadRequest = errors.New("malformed RESP request")
	errNotFloat   = errors.New("min or max is not a float")
)

func commands() map[string]command {
	ok := func(*database, []string) string { return replyOK }

	return map[string]command{
		resp.CommandPing:          exactly(0, func(*database, []string) string { return "+PONG" + crlf }),
		resp.CommandAuth:          atLeast(keyArg, ok),
		resp.CommandSelect:        exactly(keyArg, ok),
		resp.CommandSet:           keyed(exactly(keyValueArgs, (*database).setCmd)),
		resp.CommandGet:           keyed(exactly(keyArg, (*database).getCmd)),
		resp.CommandDBSize:        exactly(0, (*database).dbsize),
		resp.CommandTTL:           keyed(exactly(keyArg, (*database).ttl)),
		resp.CommandScan:          exactly(scanArgs, (*database).scan),
		resp.CommandLLen:          keyed(exactly(keyArg, (*database).llen)),
		resp.CommandLRange:        keyed(exactly(keyRangeArgs, (*database).lrange)),
		resp.CommandZCard:         keyed(exactly(keyArg, (*database).zcard)),
		resp.CommandZCount:        keyed(exactly(keyRangeArgs, (*database).zcount)),
		resp.CommandConfig:        atLeast(1, (*database).configCmd),
		resp.CommandZRangeByScore: keyed(atLeast(keyRangeArgs, (*database).zrangebyscore)),
		resp.CommandCluster:       exactly(1, (*database).clusterCmd),
		resp.CommandInfo:          exactly(1, (*database).info),
	}
}

func exactly(args int, handle handler) command {
	return command{handle: handle, minArgs: args, maxArgs: args, keyed: false}
}

func atLeast(args int, handle handler) command {
	return command{handle: handle, minArgs: args, maxArgs: math.MaxInt, keyed: false}
}

func keyed(cmd command) command {
	cmd.keyed = true

	return cmd
}

// Start runs a server until the test ends.
func Start(tb testing.TB) *Server {
	tb.Helper()

	return startNode(tb, nil, 0)
}

// StartUnix runs a server on a unix socket until the test ends; its Addr is
// the socket's path.
func StartUnix(tb testing.TB) *Server {
	tb.Helper()

	//nolint:usetesting // TempDir's path can exceed the unix socket path limit on macOS
	dir, err := os.MkdirTemp(socketRoot, "resptest")
	if err != nil {
		tb.Fatal(err)
	}

	tb.Cleanup(func() { _ = os.RemoveAll(dir) })

	listener, err := new(
		net.ListenConfig,
	).Listen(tb.Context(), string(resp.NetworkUnix), filepath.Join(dir, "redis.sock"))
	if err != nil {
		tb.Fatal(err)
	}

	return serveOn(tb, listener, nil, 0)
}

func startNode(tb testing.TB, cluster *clusterState, node int) *Server {
	tb.Helper()

	return serveOn(tb, testnet.ListenEphemeral(tb), cluster, node)
}

func serveOn(tb testing.TB, listener net.Listener, cluster *clusterState, node int) *Server {
	tb.Helper()

	srv := &Server{
		listener:   listener,
		commands:   commands(),
		mu:         sync.Mutex{},
		dbs:        make([]*database, databases),
		conns:      map[net.Conn]struct{}{},
		accepted:   0,
		subs:       map[net.Conn][]string{},
		config:     map[string]string{resp.NotifyKeyspaceEvents: ""},
		refuseSet:  false,
		refuseInfo: false,
		roundTrips: 0,
		cluster:    cluster,
		node:       node,
		runID:      rand.Text(),
	}

	for index := range srv.dbs {
		srv.dbs[index] = &database{
			srv:   srv,
			index: index,
			strs:  map[string]string{},
			lists: map[string][]string{},
			zsets: map[string]map[string]float64{},
		}
	}

	tb.Cleanup(func() {
		_ = listener.Close()

		srv.DropConnections()
	})

	go srv.accept()

	return srv
}

// RunID is the run_id the server reports in INFO server.
func (s *Server) RunID() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.runID
}

// Restart gives the server a new run_id and resets its settings, as a
// restarted Redis has, keeping its keys and its connections.
func (s *Server) Restart() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.runID = rand.Text()
	s.config = map[string]string{resp.NotifyKeyspaceEvents: ""}
}

// Addr is the host:port the server listens on.
func (s *Server) Addr() string { return s.listener.Addr().String() }

// Port is the port the server listens on.
func (s *Server) Port() string {
	_, port, _ := net.SplitHostPort(s.Addr())

	return port
}

// RoundTrips counts the batches of commands answered so far: each time the
// server has read every command a client sent and flushes the replies.
func (s *Server) RoundTrips() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.roundTrips
}

// Subscriptions counts the channel patterns the server's clients are
// subscribed to.
func (s *Server) Subscriptions() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	count := 0
	for _, patterns := range s.subs {
		count += len(patterns)
	}

	return count
}

// Accepted counts the client connections accepted so far.
func (s *Server) Accepted() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.accepted
}

// DropConnections closes every open client connection, as a restarted server
// would.
func (s *Server) DropConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()

	for conn := range s.conns {
		_ = conn.Close()
	}

	clear(s.conns)
	clear(s.subs)
}

// Config returns a server setting, as CONFIG GET would.
func (s *Server) Config(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.config[name]
}

// SetConfig changes a server setting, as an operator would; it panics for a
// value the server would refuse, a mistake in the test.
func (s *Server) SetConfig(name, value string) {
	normal, valid := settingValue(name, value)
	if !valid {
		panic(fmt.Sprintf("resptest: %s %q is not a valid value", name, value))
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.config[name] = normal
}

// KeyspaceEvents is flags spelled as Redis reports NotifyKeyspaceEvents once
// set to them: every flag once, in Redis's order, with the classes that
// make up resp.EventsAllClasses as that flag. It panics for flags Redis
// refuses, a mistake in the test.
func KeyspaceEvents(flags string) string {
	normal, valid := parseKeyspaceEvents(flags)
	if !valid {
		panic(fmt.Sprintf("resptest: %q are not keyspace event flags", flags))
	}

	return normal
}

func settingValue(name, value string) (string, bool) {
	if name != resp.NotifyKeyspaceEvents {
		return value, true
	}

	return parseKeyspaceEvents(value)
}

func parseKeyspaceEvents(flags string) (string, bool) {
	set := map[rune]bool{}

	for _, flag := range flags {
		switch {
		case string(flag) == resp.EventsAllClasses:
			for _, class := range allClasses {
				set[class] = true
			}
		case strings.ContainsRune(classOrder+keyOrder, flag):
			set[flag] = true
		default:
			return "", false
		}
	}

	return spellKeyspaceEvents(set), true
}

func spellKeyspaceEvents(set map[rune]bool) string {
	var spelled strings.Builder

	all := !strings.ContainsFunc(allClasses, func(class rune) bool { return !set[class] })
	if all {
		spelled.WriteString(resp.EventsAllClasses)
	}

	for _, flag := range classOrder + keyOrder {
		if set[flag] && (!all || !strings.ContainsRune(allClasses, flag)) {
			spelled.WriteRune(flag)
		}
	}

	return spelled.String()
}

// RefuseConfigSet makes every later CONFIG SET fail with a permission error,
// as a managed Redis or an ACL would.
func (s *Server) RefuseConfigSet() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.refuseSet = true
}

// RefuseInfo makes every later INFO fail with a permission error, as an ACL
// would.
func (s *Server) RefuseInfo() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.refuseInfo = true
}

// DB is database index, which the methods of Server act on for 0; it panics
// for an index outside [0, databases), a mistake in the test.
func (s *Server) DB(index int) DB {
	return DB{srv: s, db: s.dbs[index]}
}

// Set stores a string value in database 0.
func (s *Server) Set(key, value string) { s.DB(0).Set(key, value) }

// RPush appends values to a list in database 0.
func (s *Server) RPush(key string, values ...string) { s.DB(0).RPush(key, values...) }

// Del removes key from database 0, whatever it holds.
func (s *Server) Del(key string) { s.DB(0).Del(key) }

// ZAdd adds member to a sorted set in database 0 with score.
func (s *Server) ZAdd(key string, score float64, member string) { s.DB(0).ZAdd(key, score, member) }

// Set stores a string value.
func (d DB) Set(key, value string) {
	d.srv.mu.Lock()
	defer d.srv.mu.Unlock()

	d.db.strs[key] = value
	d.db.notify(resp.EventsString, "set", key)
}

// RPush appends values to a list.
func (d DB) RPush(key string, values ...string) {
	d.srv.mu.Lock()
	defer d.srv.mu.Unlock()

	d.db.lists[key] = append(d.db.lists[key], values...)
	d.db.notify(resp.EventsList, "rpush", key)
}

// Del removes key, whatever it holds.
func (d DB) Del(key string) {
	d.srv.mu.Lock()
	defer d.srv.mu.Unlock()

	if d.db.kindOf(key) == kindNone {
		return
	}

	delete(d.db.strs, key)
	delete(d.db.lists, key)
	delete(d.db.zsets, key)
	d.db.notify(resp.EventsGeneric, "del", key)
}

// ZAdd adds member to a sorted set with score.
func (d DB) ZAdd(key string, score float64, member string) {
	d.srv.mu.Lock()
	defer d.srv.mu.Unlock()

	if d.db.zsets[key] == nil {
		d.db.zsets[key] = map[string]float64{}
	}

	d.db.zsets[key][member] = score
	d.db.notify(resp.EventsZSet, "zadd", key)
}

func (d *database) notify(class, event, key string) {
	flags := d.srv.config[resp.NotifyKeyspaceEvents]
	if !strings.Contains(flags, resp.EventsKeyspace) {
		return
	}

	if !strings.Contains(flags, class) && !strings.Contains(flags, resp.EventsAllClasses) {
		return
	}

	channel := resp.KeyspaceChannel(d.index) + key

	for conn, patterns := range d.srv.subs {
		for _, pattern := range patterns {
			matched, err := path.Match(pattern, channel)
			if err != nil || !matched {
				continue
			}

			_, _ = io.WriteString(conn, array(bulk(resp.KindPMessage), bulk(pattern), bulk(channel), bulk(event)))
		}
	}
}

func (s *Server) accept() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}

		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.accepted++
		s.mu.Unlock()

		go s.serve(conn)
	}
}

func (s *Server) serve(conn net.Conn) {
	defer func() {
		s.mu.Lock()
		delete(s.subs, conn)
		s.mu.Unlock()

		_ = conn.Close()
	}()

	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)
	client := &client{conn: conn, writer: writer, db: 0, multi: false, queued: nil, aborted: false, asking: false}

	for {
		args, err := readCommand(reader)
		if err != nil {
			return
		}

		if !s.answer(client, args) || reader.Buffered() > 0 {
			continue
		}

		s.mu.Lock()
		s.roundTrips++
		s.mu.Unlock()

		err = writer.Flush()
		if err != nil {
			return
		}
	}
}

// client is one connection's state between its commands.
// client is one connection's state between its commands: aborted is a
// transaction a command of which was redirected, and asking a command that
// follows ASKING.
type client struct {
	conn    net.Conn
	writer  *bufio.Writer
	db      int
	multi   bool
	queued  [][]string
	aborted bool
	asking  bool
}

// answer writes the reply to args, and reports whether the reply waits for
// the end of the round trip to be flushed.
func (s *Server) answer(client *client, args []string) bool {
	name := strings.ToUpper(args[0])
	asking := client.asking
	client.asking = name == resp.CommandAsking

	switch name {
	case resp.CommandMulti:
		client.multi, client.queued, client.aborted = true, nil, false
		_, _ = client.writer.WriteString(replyOK)
	case resp.CommandExec:
		_, _ = client.writer.WriteString(s.exec(client))
		client.multi, client.queued, client.aborted = false, nil, false
	case resp.CommandAsking:
		_, _ = client.writer.WriteString(replyOK)
	case resp.CommandPSubscribe:
		s.psubscribe(client, args[1:])

		return false
	default:
		_, _ = client.writer.WriteString(s.command(client, args, asking))
	}

	return true
}

func (s *Server) command(client *client, args []string, asking bool) string {
	if moved := s.redirect(args, asking); moved != "" {
		client.aborted = client.aborted || client.multi

		return moved
	}

	if client.multi {
		client.queued = append(client.queued, args)

		return replyQueued
	}

	return s.run(client, args)
}

func (s *Server) psubscribe(client *client, patterns []string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, pattern := range patterns {
		s.subs[client.conn] = append(s.subs[client.conn], pattern)
		_, _ = client.writer.WriteString(
			array(bulk(resp.KindPSubscribe), bulk(pattern), integer(len(s.subs[client.conn]))))
	}

	_ = client.writer.Flush()
}

func (s *Server) exec(client *client) string {
	if client.aborted {
		return replyExecAbort
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	replies := make([]string, 0, len(client.queued))
	for _, args := range client.queued {
		replies = append(replies, s.runLocked(client, args))
	}

	return array(replies...)
}

func (s *Server) run(client *client, args []string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.runLocked(client, args)
}

func (s *Server) runLocked(client *client, args []string) string {
	name := strings.ToUpper(args[0])

	cmd, known := s.commands[name]
	if !known {
		return errReply(fmt.Sprintf("unknown command '%s'", args[0]))
	}

	if given := len(args) - 1; given < cmd.minArgs || given > cmd.maxArgs {
		return errReply(fmt.Sprintf("wrong number of arguments for '%s' command", strings.ToLower(args[0])))
	}

	if name == resp.CommandSelect {
		return client.selectDB(args[1])
	}

	return cmd.handle(s.dbs[client.db], args[1:])
}

func (c *client) selectDB(raw string) string {
	index, err := strconv.Atoi(raw)
	if err != nil {
		return errReply("value is not an integer or out of range")
	}

	if index < 0 || index >= databases {
		return errReply(dbOutOfRange)
	}

	c.db = index

	return replyOK
}

type kind int

const (
	kindNone kind = iota
	kindString
	kindList
	kindZSet
)

func (d *database) kindOf(key string) kind {
	if _, ok := d.strs[key]; ok {
		return kindString
	}

	if _, ok := d.lists[key]; ok {
		return kindList
	}

	if _, ok := d.zsets[key]; ok {
		return kindZSet
	}

	return kindNone
}

func (d *database) wrongType(key string, want kind) bool {
	got := d.kindOf(key)

	return got != kindNone && got != want
}

func (d *database) setCmd(args []string) string {
	delete(d.lists, args[0])
	delete(d.zsets, args[0])

	d.strs[args[0]] = args[1]

	return replyOK
}

func (d *database) getCmd(args []string) string {
	if d.wrongType(args[0], kindString) {
		return replyWrongType
	}

	val, ok := d.strs[args[0]]
	if !ok {
		return replyNil
	}

	return bulk(val)
}

func (d *database) dbsize([]string) string {
	return integer(len(d.keys()))
}

func (d *database) keys() []string {
	return slices.Sorted(slices.Values(slices.Concat(slices.Collect(maps.Keys(d.strs)),
		slices.Collect(maps.Keys(d.lists)), slices.Collect(maps.Keys(d.zsets)))))
}

func (d *database) ttl(args []string) string {
	if d.kindOf(args[0]) == kindNone {
		return integer(ttlMissing)
	}

	return integer(ttlPersistent)
}

func (d *database) scan(args []string) string {
	if args[0] != scanStart || !strings.EqualFold(args[1], resp.ArgMatch) ||
		!strings.EqualFold(args[3], resp.ArgCount) {
		return errReply(syntaxError)
	}

	keys := d.keys()
	matched := make([]string, 0, len(keys))

	for _, key := range keys {
		found, err := path.Match(args[2], key)
		if err == nil && found {
			matched = append(matched, bulk(key))
		}
	}

	return array(bulk(scanStart), array(matched...))
}

func (d *database) llen(args []string) string {
	if d.wrongType(args[0], kindList) {
		return replyWrongType
	}

	return integer(len(d.lists[args[0]]))
}

func (d *database) lrange(args []string) string {
	if d.wrongType(args[0], kindList) {
		return replyWrongType
	}

	list := d.lists[args[0]]

	start, errStart := strconv.Atoi(args[1])
	stop, errStop := strconv.Atoi(args[2])

	if errStart != nil || errStop != nil {
		return errReply("value is not an integer or out of range")
	}

	start, stop = listIndex(start, len(list)), listIndex(stop, len(list))
	if stop >= len(list) {
		stop = len(list) - 1
	}

	if start > stop {
		return array()
	}

	items := make([]string, 0, stop-start+1)
	for _, item := range list[start : stop+1] {
		items = append(items, bulk(item))
	}

	return array(items...)
}

func listIndex(idx, length int) int {
	if idx < 0 {
		return max(length+idx, 0)
	}

	return idx
}

func (d *database) zcard(args []string) string {
	if d.wrongType(args[0], kindZSet) {
		return replyWrongType
	}

	return integer(len(d.zsets[args[0]]))
}

func (d *database) zcount(args []string) string {
	if d.wrongType(args[0], kindZSet) {
		return replyWrongType
	}

	scores, err := parseScores(args[1], args[2])
	if err != nil {
		return errReply(err.Error())
	}

	count := 0

	for _, score := range d.zsets[args[0]] {
		if scores.contain(score) {
			count++
		}
	}

	return integer(count)
}

func (d *database) info(args []string) string {
	if d.srv.refuseInfo {
		return noPerm("info")
	}

	if !strings.EqualFold(args[0], resp.InfoServer) {
		return errReply(syntaxError)
	}

	return bulk("# Server" + crlf + resp.InfoRunID + ":" + d.srv.runID + crlf)
}

func (d *database) configCmd(args []string) string {
	switch sub, params := strings.ToUpper(args[0]), args[1:]; {
	case sub == resp.ConfigGet && len(params) == 1:
		value, ok := d.srv.config[params[0]]
		if !ok {
			return array()
		}

		return array(bulk(params[0]), bulk(value))
	case sub == resp.ConfigSet && len(params) == keyValueArgs:
		if d.srv.refuseSet {
			return noPerm("config|set")
		}

		value, valid := settingValue(params[0], params[1])
		if !valid {
			return errReply(fmt.Sprintf("CONFIG SET failed (possibly related to argument '%s')", params[0]))
		}

		d.srv.config[params[0]] = value

		return replyOK
	default:
		return errReply(syntaxError)
	}
}

type scored struct {
	member string
	score  float64
}

func (d *database) zrangebyscore(args []string) string {
	if d.wrongType(args[0], kindZSet) {
		return replyWrongType
	}

	scores, err := parseScores(args[1], args[2])
	if err != nil {
		return errReply(err.Error())
	}

	opts, valid := parseRangeOptions(args[keyRangeArgs:])
	if !valid {
		return errReply(syntaxError)
	}

	var hits []scored

	for member, score := range d.zsets[args[0]] {
		if scores.contain(score) {
			hits = append(hits, scored{member: member, score: score})
		}
	}

	slices.SortFunc(hits, func(a, b scored) int {
		return cmp.Or(cmp.Compare(a.score, b.score), strings.Compare(a.member, b.member))
	})

	return array(opts.reply(hits)...)
}

type rangeOptions struct {
	withScores bool
	offset     int
	count      int
}

func parseRangeOptions(args []string) (rangeOptions, bool) {
	opts := rangeOptions{withScores: false, offset: 0, count: -1}

	for len(args) > 0 {
		switch strings.ToUpper(args[0]) {
		case resp.ArgWithScores:
			opts.withScores, args = true, args[1:]
		case resp.ArgLimit:
			if len(args) < limitArgs {
				return opts, false
			}

			offset, errOffset := strconv.Atoi(args[1])
			count, errCount := strconv.Atoi(args[2])

			if errOffset != nil || errCount != nil || offset < 0 {
				return opts, false
			}

			opts.offset, opts.count, args = offset, count, args[limitArgs:]
		default:
			return opts, false
		}
	}

	return opts, true
}

func (o rangeOptions) reply(hits []scored) []string {
	hits = hits[min(o.offset, len(hits)):]
	if o.count >= 0 {
		hits = hits[:min(o.count, len(hits))]
	}

	items := make([]string, 0, len(hits))

	for _, hit := range hits {
		items = append(items, bulk(hit.member))
		if o.withScores {
			items = append(items, bulk(strconv.FormatFloat(hit.score, 'g', 17, 64)))
		}
	}

	return items
}

type scoreRange struct {
	low  bound
	high bound
}

func parseScores(low, high string) (scoreRange, error) {
	lowBound, errLow := parseBound(low)
	highBound, errHigh := parseBound(high)

	return scoreRange{low: lowBound, high: highBound}, errors.Join(errLow, errHigh)
}

func (r scoreRange) contain(score float64) bool {
	return r.low.below(score) && r.high.above(score)
}

type bound struct {
	value     float64
	exclusive bool
}

func parseBound(raw string) (bound, error) {
	text, exclusive := strings.CutPrefix(raw, exclusivePre)

	switch strings.ToLower(text) {
	case "-inf":
		return bound{value: math.Inf(-1), exclusive: exclusive}, nil
	case "+inf", "inf":
		return bound{value: math.Inf(1), exclusive: exclusive}, nil
	}

	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return bound{}, errNotFloat
	}

	return bound{value: value, exclusive: exclusive}, nil
}

func (b bound) below(score float64) bool {
	if b.exclusive {
		return b.value < score
	}

	return b.value <= score
}

func (b bound) above(score float64) bool {
	if b.exclusive {
		return score < b.value
	}

	return score <= b.value
}

func array(items ...string) string {
	return "*" + strconv.Itoa(len(items)) + crlf + strings.Join(items, "")
}

func integer(n int) string { return ":" + strconv.Itoa(n) + crlf }

func bulk(s string) string { return "$" + strconv.Itoa(len(s)) + crlf + s + crlf }

func errReply(message string) string { return "-ERR " + message + crlf }

func noPerm(command string) string {
	return "-NOPERM this user has no permissions to run the '" + command + "' command" + crlf
}

// readCommand reads one client command: an array of bulk strings.
func readCommand(reader *bufio.Reader) ([]string, error) {
	count, err := readHeader(reader, '*')
	if err != nil {
		return nil, err
	}

	if count < 1 {
		return nil, fmt.Errorf("%w: empty command", errBadRequest)
	}

	args := make([]string, count)
	for nth := range args {
		size, err := readHeader(reader, '$')
		if err != nil {
			return nil, err
		}

		buf := make([]byte, size+len(crlf))

		_, err = io.ReadFull(reader, buf)
		if err != nil {
			return nil, fmt.Errorf("read RESP bulk string: %w", err)
		}

		args[nth] = string(buf[:size])
	}

	return args, nil
}

func readHeader(reader *bufio.Reader, typ byte) (int, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return 0, fmt.Errorf("read RESP header: %w", err)
	}

	body, ok := strings.CutPrefix(strings.TrimRight(line, crlf), string(typ))
	if !ok {
		return 0, fmt.Errorf("%w: want %q header, got %q", errBadRequest, typ, line)
	}

	n, err := strconv.Atoi(body)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%w: bad length in %q", errBadRequest, line)
	}

	return n, nil
}
