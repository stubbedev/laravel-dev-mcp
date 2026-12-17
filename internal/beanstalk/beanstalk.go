// Package beanstalk is a small beanstalkd client: the commands of its text
// protocol that read a tube's state, without a client dependency.
package beanstalk

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/stubbedev/laraveld/internal/netconn"
)

// DefaultPort is the port beanstalkd listens on unless told otherwise.
const DefaultPort = 11300

// Conn is one connection to a beanstalkd server. Each call bounds its own I/O
// by the context it is given, so a connection can be kept open between calls,
// until a call fails in a way that leaves it unusable, as Usable reports. It
// is not safe for concurrent use.
type Conn struct {
	conn net.Conn
	r    *bufio.Reader
	// outOfStep is set once a call failed on I/O or on a reply it could not
	// read whole: the replies still to come no longer match the commands.
	outOfStep bool
}

// stepError is a reply read whole that the call cannot use, as an error
// reply: the replies after it are still in step with their commands.
type stepError struct{ err error }

// Error is the unusable reply's error.
func (e *stepError) Error() string { return e.err.Error() }

// Unwrap returns the unusable reply's error.
func (e *stepError) Unwrap() error { return e.err }

// The commands the client sends, and the replies it reads.
const (
	CommandStatsTube = "stats-tube"
	CommandUse       = "use"
	CommandPeekReady = "peek-ready"

	ReplyOK       = "OK"
	ReplyNotFound = "NOT_FOUND"
	ReplyUsing    = "USING"
	ReplyFound    = "FOUND"
)

// TubeStats is the job counts stats-tube reports for one tube.
type TubeStats struct {
	Name     string `yaml:"name"`
	Ready    int64  `yaml:"current-jobs-ready"`    //nolint:tagliatelle // beanstalkd's stats-tube key
	Reserved int64  `yaml:"current-jobs-reserved"` //nolint:tagliatelle // beanstalkd's stats-tube key
	Delayed  int64  `yaml:"current-jobs-delayed"`  //nolint:tagliatelle // beanstalkd's stats-tube key
}

// Job is a job peek-ready found at the head of a tube.
type Job struct {
	Tube string
	ID   uint64
	Body []byte
}

// ReplyError is an error reply sent by the server.
type ReplyError struct {
	Command string
	Reply   string
}

// Error reads as "beanstalkd: <command>: <reply>".
func (e *ReplyError) Error() string { return "beanstalkd: " + e.Command + ": " + e.Reply }

const (
	// CRLF ends every command and reply line, and the data after one.
	CRLF = "\r\n"

	// maxTubeName is the longest tube name beanstalkd accepts, in bytes.
	maxTubeName = 200
	// dataReplyFields is a reply line's name and the byte count of the data
	// that follows it, as OK sends them.
	dataReplyFields = 2
	// jobReplyFields is FOUND, the job's id and its byte count.
	jobReplyFields = 3
)

var (
	// tubeNameRe is the characters beanstalkd allows in a tube name; a name
	// cannot start with a hyphen.
	tubeNameRe = regexp.MustCompile(`^[A-Za-z0-9+/;.$_()][A-Za-z0-9\-+/;.$_()]*$`)

	errTubeName  = errors.New("not a beanstalkd tube name")
	errReply     = errors.New("unexpected beanstalkd reply")
	errOutOfStep = errors.New("beanstalkd connection out of step after an earlier failure")
)

// Dial connects to the beanstalkd server at addr. Every failure names the
// address, since that is what a user needs to fix.
func Dial(ctx context.Context, addr string) (*Conn, error) {
	netConn, err := netconn.Dial(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("beanstalkd connect (%s): %w", addr, err)
	}

	return &Conn{conn: netConn, r: bufio.NewReader(netConn), outOfStep: false}, nil
}

// Usable reports whether the connection still serves calls. A call refused
// before it is sent, as for an invalid tube name, one whose context ended
// before it was sent, and one answered with error replies leave it usable;
// one that failed on I/O or on a reply it could not read whole does not.
func (c *Conn) Usable() bool { return !c.outOfStep }

// Close closes the connection.
func (c *Conn) Close() error {
	err := c.conn.Close()
	if err != nil {
		return fmt.Errorf("close beanstalkd connection: %w", err)
	}

	return nil
}

// StatsTubes reads stats-tube for every tube in one pipelined round trip.
// The result holds the tubes that exist, keyed by name: beanstalkd creates a
// tube when it is first used and drops it once it holds no jobs and no client
// uses it, so a tube it does not know holds no jobs.
func (c *Conn) StatsTubes(ctx context.Context, tubes []string) (map[string]TubeStats, error) {
	cmds := make([]string, len(tubes))
	for i, tube := range tubes {
		cmds[i] = CommandStatsTube + " " + tube
	}

	stats := make(map[string]TubeStats, len(tubes))

	err := c.pipeline(ctx, tubes, cmds, func(tube string) error {
		tubeStats, found, err := c.readStats(tube)
		if err != nil || !found {
			return err
		}

		stats[tube] = tubeStats

		return nil
	})
	if err != nil {
		return nil, err
	}

	return stats, nil
}

// PeekReady reads the job at the head of each tube's ready queue in one
// pipelined round trip, in the order of tubes; a tube without a ready job has
// no entry. It leaves the connection using the last tube.
func (c *Conn) PeekReady(ctx context.Context, tubes []string) ([]Job, error) {
	cmds := make([]string, len(tubes))
	for i, tube := range tubes {
		cmds[i] = CommandUse + " " + tube + CRLF + CommandPeekReady
	}

	jobs := make([]Job, 0, len(tubes))

	err := c.pipeline(ctx, tubes, cmds, func(tube string) error {
		job, found, err := c.readPeek(tube)
		if err != nil || !found {
			return err
		}

		jobs = append(jobs, job)

		return nil
	})
	if err != nil {
		return nil, err
	}

	return jobs, nil
}

// pipeline writes cmds, one per tube, then reads each tube's replies with
// read, in order. The round trip is bounded as netconn.Call bounds it. A
// *stepError from read is a reply read whole, so the replies of the tubes
// after it are still read, and the call fails with the errors of every such
// reply; any other error leaves the connection out of step and ends it.
func (c *Conn) pipeline(ctx context.Context, tubes, cmds []string, read func(tube string) error) error {
	if c.outOfStep {
		return errOutOfStep
	}

	err := validateTubes(tubes)
	if err != nil {
		return err
	}

	release, err := netconn.Call(ctx, c.conn)
	if err != nil {
		c.outOfStep = ctx.Err() == nil

		return fmt.Errorf("beanstalkd call: %w", err)
	}
	defer release()

	var wire strings.Builder

	for _, cmd := range cmds {
		wire.WriteString(cmd)
		wire.WriteString(CRLF)
	}

	_, err = io.WriteString(c.conn, wire.String())
	if err != nil {
		c.outOfStep = true

		return fmt.Errorf("send beanstalkd commands: %w", err)
	}

	return c.readReplies(tubes, read)
}

// readReplies reads each tube's replies with read, as pipeline describes.
func (c *Conn) readReplies(tubes []string, read func(tube string) error) error {
	unusable := make([]error, 0, len(tubes))

	for _, tube := range tubes {
		err := read(tube)

		var stepped *stepError

		switch {
		case errors.As(err, &stepped):
			unusable = append(unusable, stepped.err)
		case err != nil:
			c.outOfStep = true

			return err
		default:
		}
	}

	return errors.Join(unusable...)
}

func validateTubes(tubes []string) error {
	for _, tube := range tubes {
		if len(tube) > maxTubeName || !tubeNameRe.MatchString(tube) {
			return fmt.Errorf("%w: %q", errTubeName, tube)
		}
	}

	return nil
}

func (c *Conn) readStats(tube string) (TubeStats, bool, error) {
	command := CommandStatsTube + " " + tube

	fields, err := c.readLine(command)
	if err != nil {
		return TubeStats{}, false, err
	}

	switch {
	case fields[0] == ReplyNotFound:
		var none TubeStats

		return none, false, nil
	case fields[0] != ReplyOK || len(fields) != dataReplyFields:
		return TubeStats{}, false, unexpected(command, fields)
	}

	data, err := c.readData(command, fields[1])
	if err != nil {
		return TubeStats{}, false, err
	}

	var stats TubeStats

	err = yaml.Unmarshal(data, &stats)
	if err != nil {
		return TubeStats{}, false, &stepError{err: fmt.Errorf("parse beanstalkd %s: %w", command, err)}
	}

	return stats, true, nil
}

// readPeek reads the replies to use and peek-ready for tube. When use fails
// with an error reply, peek-ready still answers, for the tube used before,
// so its reply is read and dropped.
func (c *Conn) readPeek(tube string) (Job, bool, error) {
	usingErr := c.readUsing(tube)

	var stepped *stepError
	if usingErr != nil && !errors.As(usingErr, &stepped) {
		return Job{}, false, usingErr
	}

	job, found, err := c.readPeekReady(tube)
	if usingErr != nil && (err == nil || errors.As(err, &stepped)) {
		return Job{}, false, usingErr
	}

	return job, found, err
}

func (c *Conn) readPeekReady(tube string) (Job, bool, error) {
	fields, err := c.readLine(CommandPeekReady)
	if err != nil {
		return Job{}, false, err
	}

	switch {
	case fields[0] == ReplyNotFound:
		var none Job

		return none, false, nil
	case fields[0] != ReplyFound || len(fields) != jobReplyFields:
		return Job{}, false, unexpected(CommandPeekReady, fields)
	}

	jobID, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return Job{}, false, fmt.Errorf("%w to %s: job id %q", errReply, CommandPeekReady, fields[1])
	}

	body, err := c.readData(CommandPeekReady, fields[2])
	if err != nil {
		return Job{}, false, err
	}

	return Job{Tube: tube, ID: jobID, Body: body}, true, nil
}

func (c *Conn) readUsing(tube string) error {
	use := CommandUse + " " + tube

	fields, err := c.readLine(use)
	if err != nil {
		return err
	}

	if fields[0] != ReplyUsing || len(fields) != dataReplyFields || fields[1] != tube {
		return unexpected(use, fields)
	}

	return nil
}

// readLine reads one reply line to command and splits it into its fields.
func (c *Conn) readLine(command string) ([]string, error) {
	line, err := c.r.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("read beanstalkd reply to %s: %w", command, err)
	}

	fields := strings.Fields(line)
	if len(fields) == 0 {
		return nil, fmt.Errorf("%w to %s: empty line", errReply, command)
	}

	return fields, nil
}

// readData reads the size bytes of data that follow a reply line, and the
// CRLF after them.
func (c *Conn) readData(command, size string) ([]byte, error) {
	length, err := strconv.Atoi(size)
	if err != nil || length < 0 {
		return nil, fmt.Errorf("%w to %s: byte count %q", errReply, command, size)
	}

	data := make([]byte, length+len(CRLF))

	_, err = io.ReadFull(c.r, data)
	if err != nil {
		return nil, fmt.Errorf("read beanstalkd reply to %s: %w", command, err)
	}

	if string(data[length:]) != CRLF {
		return nil, fmt.Errorf("%w to %s: data not followed by CRLF", errReply, command)
	}

	return data[:length], nil
}

// unexpected is the error for a reply line command does not expect: a
// *ReplyError for one of beanstalkd's error replies, which have one field and
// no data, so the replies after it stay in step.
func unexpected(command string, fields []string) error {
	if len(fields) == 1 && strings.ToUpper(fields[0]) == fields[0] {
		return &stepError{err: &ReplyError{Command: command, Reply: fields[0]}}
	}

	return fmt.Errorf("%w to %s: %q", errReply, command, strings.Join(fields, " "))
}
