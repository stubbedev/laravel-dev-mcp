// Package beanstalktest is an in-process beanstalkd for tests: a server on a
// loopback port that keeps tubes of ready, reserved and delayed jobs in memory
// and answers the commands the project's beanstalkd client sends.
package beanstalktest

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/beanstalk"
	"github.com/stubbedev/laraveld/internal/testnet"
)

// Server is a running fake beanstalkd. Its methods are safe for concurrent
// use.
type Server struct {
	listener net.Listener

	mu         sync.Mutex
	tubes      map[string]*tubeJobs
	failures   map[string]string
	conns      map[net.Conn]struct{}
	accepted   int
	nextID     uint64
	roundTrips int
}

type tubeJobs struct {
	ready    []job
	reserved []job
	delayed  []job
}

type job struct {
	id   uint64
	body string
}

// client is one connection's state between its commands: the tube it uses.
type client struct {
	using string
}

const (
	crlf           = beanstalk.CRLF
	defaultTube    = "default"
	replyNotFound  = beanstalk.ReplyNotFound + crlf
	replyUnknown   = "UNKNOWN_COMMAND" + crlf
	replyBadFormat = "BAD_FORMAT" + crlf
	statsFormat    = "---\nname: %q\ncurrent-jobs-urgent: 0\ncurrent-jobs-ready: %d\n" +
		"current-jobs-reserved: %d\ncurrent-jobs-delayed: %d\ncurrent-jobs-buried: 0\ntotal-jobs: %d\n"
)

// Start runs a server until the test ends.
func Start(tb testing.TB) *Server {
	tb.Helper()

	srv := &Server{
		listener:   testnet.ListenEphemeral(tb),
		mu:         sync.Mutex{},
		tubes:      map[string]*tubeJobs{},
		failures:   map[string]string{},
		conns:      map[net.Conn]struct{}{},
		accepted:   0,
		nextID:     0,
		roundTrips: 0,
	}

	tb.Cleanup(func() {
		_ = srv.listener.Close()

		srv.DropConnections()
	})

	go srv.accept()

	return srv
}

// Addr is the host:port the server listens on.
func (s *Server) Addr() string { return s.listener.Addr().String() }

// Port is the port the server listens on.
func (s *Server) Port() string {
	_, port, _ := net.SplitHostPort(s.Addr())

	return port
}

// Host is the host the server listens on.
func (s *Server) Host() string {
	host, _, _ := net.SplitHostPort(s.Addr())

	return host
}

// Put adds a ready job with body to the tube called name.
func (s *Server) Put(name, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	jobs := s.tube(name)
	jobs.ready = append(jobs.ready, s.newJob(body))
}

// PutDelayed adds a job with body to the tube called name that is not due
// yet.
func (s *Server) PutDelayed(name, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	jobs := s.tube(name)
	jobs.delayed = append(jobs.delayed, s.newJob(body))
}

// Reserve reserves the first ready job of the tube called name, as a worker
// would; it panics when the tube has none, a mistake in the test.
func (s *Server) Reserve(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	jobs := s.tube(name)
	if len(jobs.ready) == 0 {
		panic("beanstalktest: no ready job in tube " + name)
	}

	jobs.reserved = append(jobs.reserved, jobs.ready[0])
	jobs.ready = jobs.ready[1:]
}

// Fail makes the server answer every command naming the tube called name
// with the error reply, as beanstalkd answers INTERNAL_ERROR.
func (s *Server) Fail(name, reply string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.failures[name] = reply
}

// Accepted counts the client connections accepted so far.
func (s *Server) Accepted() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.accepted
}

// RoundTrips counts the batches of commands answered so far: each time the
// server has read every command a client sent and flushes the replies.
func (s *Server) RoundTrips() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.roundTrips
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
}

func (s *Server) tube(name string) *tubeJobs {
	jobs, ok := s.tubes[name]
	if !ok {
		jobs = &tubeJobs{ready: nil, reserved: nil, delayed: nil}
		s.tubes[name] = jobs
	}

	return jobs
}

func (s *Server) newJob(body string) job {
	s.nextID++

	return job{id: s.nextID, body: body}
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
	defer func() { _ = conn.Close() }()

	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)
	state := &client{using: defaultTube}

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}

		_, err = writer.WriteString(s.answer(state, strings.Fields(line)))
		if err != nil || reader.Buffered() > 0 {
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

func (s *Server) answer(state *client, args []string) string {
	if len(args) == 0 {
		return replyBadFormat
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if reply, failed := s.failures[args[len(args)-1]]; failed {
		return reply + crlf
	}

	switch {
	case args[0] == beanstalk.CommandStatsTube && len(args) == 2:
		return s.statsTube(args[1])
	case args[0] == beanstalk.CommandUse && len(args) == 2:
		state.using = args[1]

		return beanstalk.ReplyUsing + " " + args[1] + crlf
	case args[0] == beanstalk.CommandPeekReady && len(args) == 1:
		return s.peekReady(state.using)
	default:
		return replyUnknown
	}
}

func (s *Server) statsTube(name string) string {
	jobs, ok := s.tubes[name]
	if !ok {
		return replyNotFound
	}

	total := len(jobs.ready) + len(jobs.reserved) + len(jobs.delayed)

	return data(
		beanstalk.ReplyOK,
		fmt.Sprintf(statsFormat, name, len(jobs.ready), len(jobs.reserved), len(jobs.delayed), total),
	)
}

func (s *Server) peekReady(name string) string {
	jobs, ok := s.tubes[name]
	if !ok || len(jobs.ready) == 0 {
		return replyNotFound
	}

	head := jobs.ready[0]

	return data(fmt.Sprintf("%s %d", beanstalk.ReplyFound, head.id), head.body)
}

func data(line, body string) string {
	return fmt.Sprintf("%s %d%s%s%s", line, len(body), crlf, body, crlf)
}

// Client writes jobs to a real beanstalkd, as Laravel's BeanstalkdQueue
// would, and deletes them when the test ends.
type Client struct {
	tb   testing.TB
	conn net.Conn
	r    *bufio.Reader
	jobs []string
}

// Laravel's priority and the time-to-run of a test job, in seconds.
const (
	laravelPriority = 1024
	jobTimeToRun    = 90
)

// Dial connects to the beanstalkd at addr until the test ends, each
// command bounded by the test's deadline or timeout from now.
func Dial(tb testing.TB, addr string, timeout time.Duration) *Client {
	tb.Helper()

	conn, err := new(net.Dialer).DialContext(tb.Context(), "tcp", addr)
	if err != nil {
		tb.Fatalf("beanstalktest: connect to %s: %v", addr, err)
	}

	client := &Client{tb: tb, conn: conn, r: bufio.NewReader(conn), jobs: nil}

	tb.Cleanup(func() { _ = conn.Close() })
	tb.Cleanup(client.deleteJobs)

	err = conn.SetDeadline(time.Now().Add(timeout))
	if err != nil {
		tb.Fatalf("beanstalktest: set deadline: %v", err)
	}

	return client
}

// Put puts a job with body on tube, due after delay.
func (c *Client) Put(tube, body string, delay time.Duration) {
	c.tb.Helper()

	c.cmd(beanstalk.CommandUse + " " + tube)

	reply := c.cmd(fmt.Sprintf("put %d %d %d %d%s%s",
		laravelPriority, int(delay.Seconds()), jobTimeToRun, len(body), crlf, body))

	id, inserted := strings.CutPrefix(reply, "INSERTED ")
	if !inserted {
		c.tb.Fatalf("beanstalktest: put on %s: %s", tube, reply)
	}

	c.jobs = append(c.jobs, id)
}

// Reserve reserves a ready job of tube, as a worker would, and holds it until
// the client is closed at the end of the test.
func (c *Client) Reserve(tube string) {
	c.tb.Helper()

	c.cmd("watch " + tube)

	if tube != defaultTube {
		c.cmd("ignore " + defaultTube)
	}

	if reply := c.cmd("reserve-with-timeout 0"); !strings.HasPrefix(reply, "RESERVED") {
		c.tb.Fatalf("beanstalktest: reserve on %s: %s", tube, reply)
	}

	_, err := c.r.ReadString('\n')
	if err != nil {
		c.tb.Fatalf("beanstalktest: read the reserved job: %v", err)
	}
}

func (c *Client) deleteJobs() {
	for _, id := range c.jobs {
		if reply := c.cmd("delete " + id); reply != "DELETED" {
			c.tb.Errorf("beanstalktest: delete job %s: %s", id, reply)
		}
	}
}

// cmd sends one command and returns its reply line.
func (c *Client) cmd(command string) string {
	c.tb.Helper()

	_, err := c.conn.Write([]byte(command + crlf))
	if err != nil {
		c.tb.Fatalf("beanstalktest: %s: %v", command, err)
	}

	reply, err := c.r.ReadString('\n')
	if err != nil {
		c.tb.Fatalf("beanstalktest: %s: %v", command, err)
	}

	return strings.TrimSpace(reply)
}
