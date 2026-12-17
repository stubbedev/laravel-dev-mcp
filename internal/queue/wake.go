package queue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/laravel"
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
// server's keyspace notifications, so a caller polls when there is work
// rather than on a fixed beat.
type Wake struct {
	target    resp.Target
	pattern   string
	queues    []string
	byChannel map[string]int
	deps      WakeDeps
	wakes     chan []string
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
	return wakeOn(conn.RedisTarget(p), NewRedisKeys(p), queues, deps)
}

func wakeOn(target resp.Target, keys RedisKeys, queues []string, deps WakeDeps) *Wake {
	channel := resp.KeyspaceChannel(target.DB)
	unique := make([]string, 0, len(queues))
	byChannel := make(map[string]int, channelsPerQueue*len(queues))

	for _, queue := range queues {
		if slices.Contains(unique, queue) {
			continue
		}

		byChannel[channel+keys.List(queue)] = len(unique)
		byChannel[channel+keys.Delayed(queue)] = len(unique)
		unique = append(unique, queue)
	}

	return &Wake{
		target:    target,
		pattern:   channel + keys.ListPattern(),
		queues:    unique,
		byChannel: byChannel,
		deps:      deps,
		wakes:     make(chan []string, 1),
	}
}

// Wakes delivers the queues that received jobs, in the order they were
// given, at most once per coalescing window. Every queue is delivered each
// time the subscription is made, since a push made before it went unseen.
// Wakes that the receiver has not taken yet merge, so a slow receiver never
// holds up the subscription.
func (w *Wake) Wakes() <-chan []string { return w.wakes }

// Run turns keyspace notifications on where the server allows it, subscribes,
// and delivers wakes until ctx ends; then it returns nil. A lost subscription
// is made again after clock.Backoff, counted afresh once a subscription was
// made. When the server refuses to turn the notifications on, Run returns an
// error wrapping ErrWakeUnavailable whose message names the setting to
// enable, and WakeDeps without Claims made by rundir.NewClaims fail it with
// rundir.ErrNoClaims. Before it returns, Run releases its claim on the
// notifications, which turns them back off when no other laraveld needs them.
func (w *Wake) Run(ctx context.Context) error {
	err := w.watch(ctx)
	if errors.Is(err, rundir.ErrNoClaims) {
		return err
	}

	w.release(ctx)

	return err
}

func (w *Wake) watch(ctx context.Context) error {
	failures := 0

	for {
		err := w.subscribe(ctx)
		if errors.Is(err, ErrWakeUnavailable) || errors.Is(err, rundir.ErrNoClaims) {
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

func (w *Wake) subscribe(ctx context.Context) error {
	err := w.enableNotifications(ctx)
	if err != nil {
		return err
	}

	sub, err := resp.PSubscribe(ctx, w.target, w.pattern)
	if err != nil {
		return fmt.Errorf("subscribe to queue pushes: %w", err)
	}

	w.publish(w.queues)

	err = w.listen(ctx, sub)

	return errors.Join(fmt.Errorf("%w (%s): %w", errListened, w.target.Addr, err), sub.Close())
}

func (w *Wake) listen(ctx context.Context, sub *resp.Subscription) error {
	ctx, cancel := context.WithCancel(ctx)

	var receiving sync.WaitGroup

	defer receiving.Wait()
	defer cancel()

	messages := make(chan resp.Message)
	failed := make(chan error, 1)

	receiving.Go(func() { receive(ctx, sub, messages, failed) })

	window := pushWindow{pushed: make([]bool, len(w.queues)), fire: nil, stop: func() bool { return false }}
	defer func() { window.stop() }()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("listen for queue pushes: %w", ctx.Err())
		case err := <-failed:
			w.publish(w.selected(window.pushed))

			return err
		case msg := <-messages:
			queue, watched := w.byChannel[msg.Channel]
			if watched && isPush(msg.Payload) {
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

func receive(ctx context.Context, sub *resp.Subscription, messages chan<- resp.Message, failed chan<- error) {
	for {
		msg, err := sub.Receive(ctx)
		if err != nil {
			failed <- err

			return
		}

		select {
		case messages <- msg:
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

func (w *Wake) enableNotifications(ctx context.Context) (err error) {
	setting := w.setting()
	defer func() { err = errors.Join(err, setting.Close()) }()

	return w.deps.Claims.Raise(ctx, w.target.Addr, setting, withAllFlags) //nolint:wrapcheck // Raise names the endpoint
}

func (w *Wake) release(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()

	setting := w.setting()
	rel, err := w.deps.Claims.Release(ctx, w.target.Addr, setting)

	err = errors.Join(err, setting.Close())
	if err != nil {
		w.deps.Lost(fmt.Errorf("turn keyspace notifications back off: %w", err))
	}

	if rel.Outcome == rundir.ReleaseRestored {
		w.deps.Released(fmt.Sprintf("restored %s on %s to %q", resp.NotifyKeyspaceEvents, rel.Endpoint, rel.Original))
	}

	if rel.Outcome == rundir.ReleaseChanged {
		w.deps.Released(fmt.Sprintf("left %s on %s at %q: it changed since laraveld turned keyspace notifications on "+
			"(it was %q before)", resp.NotifyKeyspaceEvents, rel.Endpoint, rel.Current, rel.Original))
	}
}

func withAllFlags(current string) string {
	return current + missingFlags(current)
}

func (w *Wake) setting() *keyspaceSetting {
	return &keyspaceSetting{target: w.target, conn: nil}
}

// keyspaceSetting is a server's NotifyKeyspaceEvents, read and changed over a
// connection made on first use.
type keyspaceSetting struct {
	target resp.Target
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
	if s.conn == nil {
		conn, err := resp.Dial(ctx, s.target)
		if err != nil {
			return nil, fmt.Errorf("connect to change keyspace notifications: %w", err)
		}

		s.conn = conn
	}

	reply, err := s.conn.Cmd(ctx, append([]string{resp.CommandConfig, subcommand}, args...)...)
	if err != nil {
		return nil, configFailed(s.target.Addr, subcommand, err)
	}

	return reply, nil
}

func configFailed(addr, subcommand string, err error) error {
	if _, refused := errors.AsType[*resp.ReplyError](err); !refused {
		return fmt.Errorf(
			"%s %s %s (%s): %w",
			resp.CommandConfig,
			subcommand,
			resp.NotifyKeyspaceEvents,
			addr,
			err,
		)
	}

	return fmt.Errorf("%w: %s %s refused (%w); set %s to include %q on %s to start workers as jobs are pushed",
		ErrWakeUnavailable, resp.CommandConfig, subcommand, err,
		resp.NotifyKeyspaceEvents, resp.EventsKeyspace+classFlags, addr)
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
