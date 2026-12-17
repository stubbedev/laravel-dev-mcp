// Package resp is a small RESP2 client: just enough Redis to inspect cache and
// queue state without a Redis dependency, which would grow a binary kept
// deliberately small.
package resp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// Conn is one connection to a Redis server. Each call bounds its own I/O by
// the context it is given, so a connection can be kept open between calls. It
// is not safe for concurrent use.
type Conn struct {
	conn net.Conn
	r    *bufio.Reader
}

// Network is how a Target is reached.
type Network string

// The networks a Target is reached over: NetworkTCP to a host:port,
// NetworkUnix to the path of a unix socket.
const (
	NetworkTCP  Network = "tcp"
	NetworkUnix Network = "unix"
)

// Target is where and as whom to connect to one Redis database: Addr is a
// host:port or a socket path, as Network says.
type Target struct {
	Network  Network
	Addr     string
	Username string // Redis 6+ ACL user; empty authenticates as default
	Password string
	DB       int
}

// Reply is one command's outcome in a pipeline: its decoded value, or the
// error reply the server sent for it.
type Reply struct {
	Value any
	Err   error
}

// ReplyError is an error reply sent by the server. The connection stays usable
// after one.
type ReplyError struct {
	Message string
}

// Error reads as "redis: <message>".
func (e *ReplyError) Error() string { return "redis: " + e.Message }

const (
	// ioTimeout bounds one call's reads and writes when its context carries
	// no deadline of its own.
	ioTimeout = 30 * time.Second
	// dialTimeout bounds connecting, so a firewalled port fails fast.
	dialTimeout = 5 * time.Second
	// crlfLen is the length of the CRLF that terminates every RESP line.
	crlfLen = 2
	// minLineLen is the shortest valid RESP line: a type byte plus CRLF.
	minLineLen = 1 + crlfLen
	// scanBatch is the COUNT hint each SCAN step sends.
	scanBatch = "200"
	// scanStart is the cursor that starts a SCAN walk and ends it when
	// the server returns it.
	scanStart    = "0"
	scanReplyLen = 2
)

var (
	errShortReply  = errors.New("short RESP reply")
	errUnknownType = errors.New("unknown RESP type")
	errReplyType   = errors.New("unexpected redis reply")
)

// Dial connects, authenticates and selects the target database. Every failure
// names the address, since that is what a user needs to fix.
func Dial(ctx context.Context, target Target) (*Conn, error) {
	var dialer net.Dialer

	dialer.Timeout = dialTimeout

	netConn, err := dialer.DialContext(ctx, string(target.Network), target.Addr)
	if err != nil {
		return nil, fmt.Errorf("redis connect (%s): %w", target.Addr, err)
	}

	client := &Conn{conn: netConn, r: bufio.NewReader(netConn)}

	err = client.handshake(ctx, target)
	if err != nil {
		_ = client.Close()

		return nil, fmt.Errorf("redis connect (%s): %w", target.Addr, err)
	}

	return client, nil
}

// Close closes the connection.
func (c *Conn) Close() error {
	err := c.conn.Close()
	if err != nil {
		return fmt.Errorf("close redis connection: %w", err)
	}

	return nil
}

// Cmd sends one command and returns the decoded reply (string, int64, nil, or
// []any for arrays). An error reply is returned as a *ReplyError.
func (c *Conn) Cmd(ctx context.Context, args ...string) (any, error) {
	replies, err := c.Do(ctx, args)
	if err != nil {
		return nil, err
	}

	return replies[0].Value, replies[0].Err
}

// Do pipelines cmds: it writes them all, then reads one reply per command, in
// order. An error reply lands in its command's Reply and leaves the others
// intact; the returned error is for a failure that breaks the connection.
// The round trip ends at ctx's deadline, or ioTimeout from now without one,
// and as soon as ctx is cancelled.
func (c *Conn) Do(ctx context.Context, cmds ...[]string) ([]Reply, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(ioTimeout)
	}

	release, err := c.bind(ctx, deadline)
	if err != nil {
		return nil, err
	}
	defer release()

	var wire strings.Builder

	for _, args := range cmds {
		writeCommand(&wire, args)
	}

	_, err = io.WriteString(c.conn, wire.String())
	if err != nil {
		return nil, fmt.Errorf("send redis commands: %w", err)
	}

	replies := make([]Reply, len(cmds))
	for nth := range replies {
		val, err := readReply(c.r)
		if _, isReply := errors.AsType[*ReplyError](err); err != nil && !isReply {
			return nil, err
		}

		replies[nth] = Reply{Value: val, Err: err}
	}

	return replies, nil
}

// writeCommand appends one command to wire as a RESP array of bulk strings.
func writeCommand(wire *strings.Builder, args []string) {
	fmt.Fprintf(wire, "*%d\r\n", len(args))

	for _, a := range args {
		fmt.Fprintf(wire, "$%d\r\n%s\r\n", len(a), a)
	}
}

// readReply decodes one RESP2 reply. An error reply comes back as a
// *ReplyError after it has been read in full, so the stream stays in sync;
// any other error leaves the stream unusable.
func readReply(reader *bufio.Reader) (any, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("read RESP reply: %w", err)
	}

	if len(line) < minLineLen {
		return nil, fmt.Errorf("%w %q", errShortReply, line)
	}

	typ, body := line[0], strings.TrimRight(line[1:], "\r\n")
	switch typ {
	case '+':
		return body, nil
	case '-':
		return nil, &ReplyError{Message: body}
	case ':':
		num, err := strconv.ParseInt(body, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse RESP integer: %w", err)
		}

		return num, nil
	case '$':
		return readBulk(reader, body)
	case '*':
		return readArray(reader, body)
	default:
		return nil, fmt.Errorf("%w %q", errUnknownType, typ)
	}
}

// readBulk reads a bulk string's payload, given its length header.
func readBulk(reader *bufio.Reader, header string) (any, error) {
	size, err := strconv.Atoi(header)
	if err != nil {
		return nil, fmt.Errorf("parse RESP bulk length: %w", err)
	}

	if size < 0 {
		return nil, nil //nolint:nilnil // a null bulk string is a valid reply (missing key), not an error
	}

	buf := make([]byte, size+crlfLen)

	_, err = io.ReadFull(reader, buf)
	if err != nil {
		return nil, fmt.Errorf("read RESP bulk string: %w", err)
	}

	return string(buf[:size]), nil
}

// readArray reads an array's elements, given its length header. An element
// that is an error reply fails the array, but only after every element has
// been read.
func readArray(reader *bufio.Reader, header string) (any, error) {
	size, err := strconv.Atoi(header)
	if err != nil {
		return nil, fmt.Errorf("parse RESP array length: %w", err)
	}

	if size < 0 {
		return nil, nil //nolint:nilnil // a null array is a valid reply, not an error
	}

	var firstReplyErr *ReplyError

	arr := make([]any, size)
	for i := range arr {
		arr[i], err = readReply(reader)
		if err == nil {
			continue
		}

		replyErr, isReply := errors.AsType[*ReplyError](err)
		if !isReply {
			return nil, err
		}

		if firstReplyErr == nil {
			firstReplyErr = replyErr
		}
	}

	if firstReplyErr != nil {
		return nil, firstReplyErr
	}

	return arr, nil
}

// Get returns a string key's value and whether the key exists.
func (c *Conn) Get(ctx context.Context, key string) (string, bool, error) {
	reply, err := c.Cmd(ctx, CommandGet, key)
	if err != nil {
		return "", false, err
	}

	if reply == nil {
		return "", false, nil
	}

	value, isString := reply.(string)
	if !isString {
		return "", false, fmt.Errorf("%w: %s %s replied %T, want a string", errReplyType, CommandGet, key, reply)
	}

	return value, true, nil
}

// Int sends a command whose reply is an integer; a reply of any other type is
// an error.
func (c *Conn) Int(ctx context.Context, args ...string) (int64, error) {
	reply, err := c.Cmd(ctx, args...)
	if err != nil {
		return 0, err
	}

	num, isInt := reply.(int64)
	if !isInt {
		return 0, fmt.Errorf("%w: %s replied %T, want an integer", errReplyType, strings.Join(args, " "), reply)
	}

	return num, nil
}

// RunID is the server's run_id, from INFO server: it names one run of one
// server, whatever address reaches it.
func (c *Conn) RunID(ctx context.Context) (string, error) {
	reply, err := c.Cmd(ctx, CommandInfo, InfoServer)
	if err != nil {
		return "", err
	}

	info, isString := reply.(string)
	if !isString {
		return "", fmt.Errorf("%w: %s %s replied %T, want text", errReplyType, CommandInfo, InfoServer, reply)
	}

	for line := range strings.Lines(info) {
		if id, found := strings.CutPrefix(strings.TrimRight(line, "\r\n"), InfoRunID+":"); found && id != "" {
			return id, nil
		}
	}

	return "", fmt.Errorf("%w: %s %s has no %s", errReplyType, CommandInfo, InfoServer, InfoRunID)
}

// GlobEscape escapes the glob metacharacters of literal, so a pattern built
// on it, as by SCAN MATCH or PSUBSCRIBE, matches it only as it is.
func GlobEscape(literal string) string {
	return strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`, "]", `\]`).Replace(literal)
}

// Scan returns up to limit keys matching pattern via a bounded SCAN walk.
func (c *Conn) Scan(ctx context.Context, pattern string, limit int) ([]string, error) {
	cursor := scanStart

	var keys []string

	for {
		reply, err := c.Cmd(ctx, CommandScan, cursor, ArgMatch, pattern, ArgCount, scanBatch)
		if err != nil {
			return nil, err
		}

		next, batch, err := parseScanReply(reply)
		if err != nil {
			return nil, err
		}

		for _, key := range batch {
			keys = append(keys, key)
			if len(keys) >= limit {
				return keys, nil
			}
		}

		cursor = next
		if cursor == scanStart {
			return keys, nil
		}
	}
}

// handshake authenticates and selects the target database, as needed.
func (c *Conn) handshake(ctx context.Context, target Target) error {
	if target.Password != "" {
		auth := []string{CommandAuth, target.Password}
		if target.Username != "" {
			auth = []string{CommandAuth, target.Username, target.Password}
		}

		_, err := c.Cmd(ctx, auth...)
		if err != nil {
			return err
		}
	}

	if target.DB != 0 {
		_, err := c.Cmd(ctx, CommandSelect, strconv.Itoa(target.DB))
		if err != nil {
			return err
		}
	}

	return nil
}

// bind sets the socket deadline for one call, where the zero time means
// none, and interrupts blocked I/O when ctx is cancelled. The returned func
// undoes the interruption hook.
func (c *Conn) bind(ctx context.Context, deadline time.Time) (func() bool, error) {
	err := ctx.Err()
	if err != nil {
		return nil, fmt.Errorf("redis call: %w", err)
	}

	err = c.conn.SetDeadline(deadline)
	if err != nil {
		return nil, fmt.Errorf("set redis deadline: %w", err)
	}

	return context.AfterFunc(ctx, func() { _ = c.conn.SetDeadline(time.Unix(1, 0)) }), nil
}

func parseScanReply(reply any) (string, []string, error) {
	arr, isArray := reply.([]any)
	if !isArray || len(arr) != scanReplyLen {
		return "", nil, fmt.Errorf("%w: SCAN replied %v, want a cursor and keys", errReplyType, reply)
	}

	cursor, isString := arr[0].(string)
	batch, isBatch := arr[1].([]any)

	if !isString || !isBatch {
		return "", nil, fmt.Errorf("%w: SCAN replied %v, want a cursor and keys", errReplyType, reply)
	}

	keys := make([]string, 0, len(batch))

	for _, key := range batch {
		text, isText := key.(string)
		if !isText {
			return "", nil, fmt.Errorf("%w: SCAN key %v, want a string", errReplyType, key)
		}

		keys = append(keys, text)
	}

	return cursor, keys, nil
}

// Addrs are the addresses of targets, in order.
func Addrs(targets []Target) []string {
	addrs := make([]string, len(targets))
	for i, target := range targets {
		addrs[i] = target.Addr
	}

	return addrs
}
