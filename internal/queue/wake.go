package queue

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/dbconn"
	"github.com/stubbedev/laraveld/internal/resp"
	"github.com/stubbedev/laraveld/internal/rundir"
)

const (
	// WakeIdlePoll is how often an idle group reads its backlog while a Wake
	// watches its queues. The poll stays as a safety net for pushes made
	// while the subscription was down.
	WakeIdlePoll = 30 * time.Second
	// WakeCoalesce is how long a Wake collects pushes before it delivers
	// them as one wake.
	WakeCoalesce  = 200 * time.Millisecond
	classFlags    = resp.EventsList + resp.EventsZSet
	configPairLen = 2
	// channelsPerQueue are a queue's list and its delayed set.
	channelsPerQueue = 2
	// releaseTimeout bounds giving keyspace notifications back as Run
	// ends, when the server may be gone.
	releaseTimeout = 5 * time.Second
)

var (
	// ErrWakeUnavailable reports that the server does not announce pushes
	// and refuses to be told to: polling alone has to notice new jobs.
	ErrWakeUnavailable = errors.New("redis keyspace notifications unavailable")
	errConfigReply     = errors.New("unexpected CONFIG GET reply")
	errListened        = errors.New("redis subscription lost")
	// errServerRestarted is a server whose keyspace notifications were
	// claimed under a run_id it no longer reports: they are left as they
	// are, since they may now be another laraveld's, and its claims are
	// dropped.
	errServerRestarted = fmt.Errorf("%w: the redis server restarted since laraveld claimed its keyspace notifications",
		rundir.ErrSettingGone)
)

// WakeDeps are a Wake's effects.
type WakeDeps struct {
	// Clock times the coalescing window and the reconnect backoff.
	Clock clock.Clock
	// Lost is told why the subscription was lost or could not be made,
	// before each wait to subscribe again, and why keyspace notifications
	// could not be given back as Run ends.
	Lost func(error)
	// Claims records that the wake turned keyspace notifications on, so the
	// last laraveld that needs them turns them off again. It must come from
	// rundir.NewClaims.
	Claims rundir.Claims
	// Released is told, as Run ends, how the wake left the keyspace
	// notifications it turned on, when it was the last to need them.
	Released func(string)
}

// Wake announces pushes to a set of redis queues as they happen, from the
// keyspace notifications of every primary that holds them, so a caller polls
// when there is work rather than on a fixed beat.
type Wake struct {
	store      resp.Store
	keyPattern string
	queues     []string
	byKey      map[string]int
	claimed    map[string]claimedServer
	deps       WakeDeps
	wakes      chan []string
}

// NewWake returns the wake source for queues of conn, or false when conn's
// driver does not announce pushes.
func NewWake(p *laravel.Project, conn Connection, queues []string, deps WakeDeps) (*Wake, bool) {
	if conn.spec.openWake == nil {
		return nil, false
	}

	return conn.spec.openWake(p, conn, queues, deps), true
}

func openRedisWake(p *laravel.Project, conn Connection, queues []string, deps WakeDeps) *Wake {
	store, keys := conn.resolveRedis(p)

	return wakeOn(store, keys, queues, deps)
}

func wakeOn(store resp.Store, keys RedisKeys, queues []string, deps WakeDeps) *Wake {
	unique := make([]string, 0, len(queues))
	byKey := make(map[string]int, channelsPerQueue*len(queues))

	for _, queue := range queues {
		if slices.Contains(unique, queue) {
			continue
		}

		byKey[keys.List(queue)] = len(unique)
		byKey[keys.Delayed(queue)] = len(unique)
		unique = append(unique, queue)
	}

	return &Wake{
		store:      store,
		keyPattern: keys.ListPattern(),
		queues:     unique,
		byKey:      byKey,
		claimed:    map[string]claimedServer{},
		deps:       deps,
		wakes:      make(chan []string, 1),
	}
}

// Wakes delivers the queues that received jobs, in the order they were
// given, at most once per coalescing window. Every queue is delivered each
// time the subscription is made, since a push made before it went unseen.
// Wakes that the receiver has not taken yet merge, so a slow receiver never
// holds up the subscription.
func (w *Wake) Wakes() <-chan []string { return w.wakes }

// Run turns keyspace notifications on where each primary allows it,
// subscribes to every primary, since a server announces only the pushes to
// its own keys, and delivers wakes until ctx ends; then it returns nil. A
// lost subscription is made again, on the primaries as they are then, after
// clock.Backoff, counted afresh once a subscription was made. When a server
// refuses to turn the notifications on, Run returns an error wrapping
// ErrWakeUnavailable whose message names the setting to enable; a redis
// config laraveld cannot connect with fails it with dbconn.ErrRedisConfig,
// and WakeDeps without Claims made by rundir.NewClaims with
// rundir.ErrNoClaims. Before it returns, Run releases its claims on the
// notifications, which turns them back off where no other laraveld needs
// them.
func (w *Wake) Run(ctx context.Context) error {
	err := w.watch(ctx)
	if !errors.Is(err, rundir.ErrNoClaims) {
		w.release(ctx)
	}

	closeErr := w.store.Close()
	if closeErr != nil {
		w.deps.Lost(fmt.Errorf("close the connections to find the redis primaries: %w", closeErr))
	}

	return err
}

func fatal(err error) bool {
	return errors.Is(err, ErrWakeUnavailable) || errors.Is(err, rundir.ErrNoClaims) ||
		errors.Is(err, dbconn.ErrRedisConfig)
}

func (w *Wake) watch(ctx context.Context) error {
	failures := 0

	for {
		err := w.subscribe(ctx)
		if fatal(err) {
			return err
		}

		select {
		case <-ctx.Done():
			return nil
		default:
		}

		if errors.Is(err, errListened) {
			failures = 0
		}

		failures++

		w.deps.Lost(err)

		fired, stop := w.deps.Clock.Timer(clock.Backoff(failures))

		select {
		case <-ctx.Done():
			stop()

			return nil
		case <-fired:
		}
	}
}

func (w *Wake) subscribe(ctx context.Context) (err error) {
	primaries, err := w.store.Primaries(ctx)
	if err != nil {
		return fmt.Errorf("find the redis primaries: %w", err)
	}

	for _, target := range primaries {
		err = w.enableNotifications(ctx, target)
		if err != nil {
			return err
		}
	}

	subs := make([]subscription, 0, len(primaries))

	defer func() {
		for _, sub := range subs {
			err = errors.Join(err, sub.Close())
		}
	}()

	for _, target := range primaries {
		channel := resp.KeyspaceChannel(target.DB)

		sub, subErr := resp.PSubscribe(ctx, target, channel+w.keyPattern)
		if subErr != nil {
			return fmt.Errorf("subscribe to queue pushes: %w", subErr)
		}

		subs = append(subs, subscription{Subscription: sub, channel: channel})
	}

	w.publish(w.queues)

	return fmt.Errorf("%w (%s): %w", errListened, strings.Join(resp.Addrs(primaries), ", "), w.listen(ctx, subs))
}

// subscription is a subscription to the keyspace notifications of one
// server, whose channels are channel followed by a key.
type subscription struct {
	*resp.Subscription

	channel string
}

// keyEvent is an event the server announced on a key.
type keyEvent struct {
	key   string
	event string
}

func (w *Wake) listen(ctx context.Context, subs []subscription) error {
	ctx, cancel := context.WithCancel(ctx)

	var receiving sync.WaitGroup

	defer receiving.Wait()
	defer cancel()

	events := make(chan keyEvent)
	failed := make(chan error, len(subs))

	for _, sub := range subs {
		receiving.Go(func() { receive(ctx, sub, events, failed) })
	}

	window := pushWindow{pushed: make([]bool, len(w.queues)), fire: nil, stop: func() bool { return false }}
	defer func() { window.stop() }()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("listen for queue pushes: %w", ctx.Err())
		case err := <-failed:
			w.publish(w.selected(window.pushed))

			return err
		case pushed := <-events:
			queue, watched := w.byKey[pushed.key]
			if watched && isPush(pushed.event) {
				window.note(queue, w.deps.Clock)
			}
		case <-window.fire:
			w.publish(w.selected(window.pushed))
			window.close()
		}
	}
}

// pushWindow collects the queues pushed to until its timer fires.
type pushWindow struct {
	pushed []bool
	fire   <-chan time.Time
	stop   func() bool
}

func (p *pushWindow) note(queue int, clk clock.Clock) {
	p.pushed[queue] = true

	if p.fire == nil {
		p.fire, p.stop = clk.Timer(WakeCoalesce)
	}
}

func (p *pushWindow) close() {
	clear(p.pushed)
	p.fire = nil
}

func receive(ctx context.Context, sub subscription, events chan<- keyEvent, failed chan<- error) {
	for {
		msg, err := sub.Receive(ctx)
		if err != nil {
			failed <- err

			return
		}

		key, onKey := strings.CutPrefix(msg.Channel, sub.channel)
		if !onKey {
			continue
		}

		select {
		case events <- keyEvent{key: key, event: msg.Payload}:
		case <-ctx.Done():
			return
		}
	}
}

func isPush(event string) bool {
	switch event {
	case "rpush", "lpush", "zadd":
		return true
	default:
		return false
	}
}

func (w *Wake) selected(pushed []bool) []string {
	out := make([]string, 0, len(w.queues))

	for i, queue := range w.queues {
		if pushed[i] {
			out = append(out, queue)
		}
	}

	return out
}

func (w *Wake) publish(queues []string) {
	if len(queues) == 0 {
		return
	}

	for {
		select {
		case w.wakes <- queues:
			return
		default:
		}

		select {
		case waiting := <-w.wakes:
			queues = slices.DeleteFunc(slices.Clone(w.queues), func(queue string) bool {
				return !slices.Contains(queues, queue) && !slices.Contains(waiting, queue)
			})
		default:
		}
	}
}

// claimedServer is a primary the wake claimed keyspace notifications on,
// and the run_id it claimed them under.
type claimedServer struct {
	target resp.Target
	server string
}

func (w *Wake) enableNotifications(ctx context.Context, target resp.Target) (err error) {
	setting := &keyspaceSetting{target: target, server: "", conn: nil}
	defer func() { err = errors.Join(err, setting.Close()) }()

	err = setting.connect(ctx)
	if err != nil {
		return err
	}

	w.claimed[target.Addr] = claimedServer{target: target, server: setting.server}

	return w.deps.Claims.Raise(ctx, setting.server, setting, withAllFlags) //nolint:wrapcheck // Raise names the server
}

func (w *Wake) release(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()

	for _, addr := range slices.Sorted(maps.Keys(w.claimed)) {
		w.releaseOn(ctx, w.claimed[addr])
	}
}

func (w *Wake) releaseOn(ctx context.Context, claimed claimedServer) {
	setting := &keyspaceSetting{target: claimed.target, server: claimed.server, conn: nil}
	rel, err := w.deps.Claims.Release(ctx, claimed.server, setting)

	err = errors.Join(err, setting.Close())
	if err != nil {
		w.deps.Lost(fmt.Errorf("turn keyspace notifications back off: %w", err))
	}

	addr := claimed.target.Addr

	if rel.Outcome == rundir.ReleaseRestored {
		w.deps.Released(fmt.Sprintf("restored %s on %s to %q", resp.NotifyKeyspaceEvents, addr, rel.Original))
	}

	if rel.Outcome == rundir.ReleaseChanged {
		w.deps.Released(fmt.Sprintf("left %s on %s at %q: it changed since laraveld turned keyspace notifications on "+
			"(it was %q before)", resp.NotifyKeyspaceEvents, addr, rel.Current, rel.Original))
	}
}

func withAllFlags(current string) string {
	return current + missingFlags(current)
}

// keyspaceSetting is the NotifyKeyspaceEvents of the server with the run_id
// server, read and changed over a connection made on first use. The run_id
// names the server whatever address reaches it; an empty one is learnt on
// connecting, and a server that reports another one is not the server.
type keyspaceSetting struct {
	target resp.Target
	server string
	conn   *resp.Conn
}

func (s *keyspaceSetting) Get(ctx context.Context) (string, error) {
	reply, err := s.config(ctx, resp.ConfigGet, resp.NotifyKeyspaceEvents)
	if err != nil {
		return "", err
	}

	current, err := configValue(reply)
	if err != nil {
		return "", fmt.Errorf("read %s (%s): %w", resp.NotifyKeyspaceEvents, s.target.Addr, err)
	}

	return current, nil
}

func (s *keyspaceSetting) Set(ctx context.Context, value string) error {
	_, err := s.config(ctx, resp.ConfigSet, resp.NotifyKeyspaceEvents, value)

	return err
}

func (s *keyspaceSetting) Close() error {
	if s.conn == nil {
		return nil
	}

	return s.conn.Close() //nolint:wrapcheck // Close names what it closes
}

func (s *keyspaceSetting) config(ctx context.Context, subcommand string, args ...string) (any, error) {
	err := s.connect(ctx)
	if err != nil {
		return nil, err
	}

	reply, err := s.conn.Cmd(ctx, append([]string{resp.CommandConfig, subcommand}, args...)...)
	if err != nil {
		return nil, commandFailed(
			s.target.Addr,
			[]string{resp.CommandConfig, subcommand},
			resp.NotifyKeyspaceEvents,
			err,
		)
	}

	return reply, nil
}

func (s *keyspaceSetting) connect(ctx context.Context) error {
	if s.conn != nil {
		return nil
	}

	conn, err := resp.Dial(ctx, s.target)
	if err != nil {
		return fmt.Errorf("connect to change keyspace notifications: %w", err)
	}

	server, err := conn.RunID(ctx)
	if err != nil {
		return errors.Join(
			commandFailed(s.target.Addr, []string{resp.CommandInfo, resp.InfoServer}, resp.InfoRunID, err),
			conn.Close(),
		)
	}

	if s.server != "" && server != s.server {
		return errors.Join(fmt.Errorf("%w: %s reports %s %s, not %s", errServerRestarted, s.target.Addr,
			resp.InfoRunID, server, s.server), conn.Close())
	}

	s.server, s.conn = server, conn

	return nil
}

// commandFailed is why command failed to read or change subject on the
// server at addr; a command the server refuses makes the wake unavailable.
func commandFailed(addr string, command []string, subject string, err error) error {
	words := strings.Join(command, " ")

	if _, refused := errors.AsType[*resp.ReplyError](err); !refused {
		return fmt.Errorf("%s %s (%s): %w", words, subject, addr, err)
	}

	return fmt.Errorf("%w: %s refused (%w); set %s to include %q on %s to start workers as jobs are pushed",
		ErrWakeUnavailable, words, err, resp.NotifyKeyspaceEvents, resp.EventsKeyspace+classFlags, addr)
}

func configValue(reply any) (string, error) {
	pair, isPair := reply.([]any)
	if !isPair || len(pair) != configPairLen {
		return "", fmt.Errorf("%w: %v", errConfigReply, reply)
	}

	value, isString := pair[1].(string)
	if !isString {
		return "", fmt.Errorf("%w: %v", errConfigReply, reply)
	}

	return value, nil
}

func missingFlags(current string) string {
	var missing strings.Builder

	if !strings.Contains(current, resp.EventsKeyspace) {
		missing.WriteString(resp.EventsKeyspace)
	}

	if strings.Contains(current, resp.EventsAllClasses) {
		return missing.String()
	}

	for _, flag := range classFlags {
		if !strings.ContainsRune(current, flag) {
			missing.WriteRune(flag)
		}
	}

	return missing.String()
}
