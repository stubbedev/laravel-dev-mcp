package queue

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/dbconn"
	"github.com/stubbedev/laraveld/internal/resp"
)

const (
	defaultRedisConnection = "default"
	redisQueueKeyPrefix    = "queues:"
	redisDelayedSuffix     = ":delayed"
	redisReservedSuffix    = ":reserved"
	redisNegInf            = "-inf"
	redisPosInf            = "+inf"
	redisExclusive         = "("
	redisCounts            = 5
	// redisCmdsPerQueue is how many commands redisCommands sends for each
	// queue.
	redisCmdsPerQueue = redisCounts + 1
	// redisTransactionCmds is MULTI and EXEC around the per-queue commands.
	redisTransactionCmds = 2
)

var errRedisReply = errors.New("unexpected redis reply")

// redisProbe counts Laravel's three per-queue structures: the ready list
// queues:<q>, the delayed sorted set queues:<q>:delayed scored by the time a
// job becomes due, and the reserved sorted set queues:<q>:reserved scored by
// the time a reservation expires (reserved at + retry_after).
type redisProbe struct {
	target resp.Target
	keys   RedisKeys
	cut    cutoffs
	conn   *resp.Conn
}

// RedisKeys names a project's redis queue keys.
type RedisKeys struct {
	prefix string
}

// NewRedisKeys returns the key names under the project's dbconn.RedisPrefix.
func NewRedisKeys(p *laravel.Project) RedisKeys {
	return RedisKeys{prefix: dbconn.RedisPrefix(p)}
}

// List is the full key of queue's ready list; the delayed and reserved sets
// share it as their stem. A hash-tagged name such as {default} is used as it
// is, as Laravel does.
func (k RedisKeys) List(queue string) string {
	return k.prefix + redisQueueKeyPrefix + queue
}

// Delayed is the full key of queue's delayed sorted set.
func (k RedisKeys) Delayed(queue string) string {
	return k.List(queue) + redisDelayedSuffix
}

// ListPattern is a glob that matches every queue key: the ready lists and the
// sets that share their stem.
func (k RedisKeys) ListPattern() string {
	return resp.GlobEscape(k.List("")) + "*"
}

// RedisTarget is the redis server a redis queue's lists live on.
func (c Connection) RedisTarget(p *laravel.Project) resp.Target {
	return dbconn.RedisTarget(p, cmp.Or(laravel.ScalarString(c.config[laravel.ConnectionKey]), defaultRedisConnection))
}

func openRedisProbe(p *laravel.Project, conn Connection) *redisProbe {
	return &redisProbe{
		target: conn.RedisTarget(p),
		keys:   NewRedisKeys(p),
		cut:    conn.cut,
		conn:   nil,
	}
}

// Depths sends every queue's counts in one MULTI/EXEC transaction, pipelined
// in a single round trip, so all numbers come from one instant of the store.
func (r *redisProbe) Depths(ctx context.Context, queues []string, now time.Time) ([]Depth, error) {
	if len(queues) == 0 {
		return []Depth{}, nil
	}

	replies, err := r.do(ctx, redisCommands(r.keys, queues, r.cut, now))
	if err != nil {
		return nil, fmt.Errorf("read redis queue depths (%s): %w", r.target.Addr, err)
	}

	return redisDepths(queues, replies)
}

// Close closes the connection, if one is open.
func (r *redisProbe) Close() error {
	if r.conn == nil {
		return nil
	}

	err := r.conn.Close()
	r.conn = nil

	if err != nil {
		return fmt.Errorf("close the redis queue connection (%s): %w", r.target.Addr, err)
	}

	return nil
}

// do runs cmds on the open connection, dialing when there is none. A broken
// connection is replaced once.
func (r *redisProbe) do(ctx context.Context, cmds [][]string) ([]resp.Reply, error) {
	var stale error

	if r.conn != nil {
		replies, err := r.conn.Do(ctx, cmds...)
		if err == nil {
			return replies, nil
		}

		stale = errors.Join(err, r.Close())
	}

	conn, err := resp.Dial(ctx, r.target)
	if err != nil {
		return nil, errors.Join(stale, err)
	}

	replies, err := conn.Do(ctx, cmds...)
	if err != nil {
		return nil, errors.Join(stale, err, conn.Close())
	}

	r.conn = conn

	return replies, nil
}

// redisCommands builds MULTI, five counts and the next due time per queue,
// EXEC. Per queue:
//
//	LLEN          <list>                           ready
//	ZCOUNT        <list>:delayed  -inf  <now>      due (Laravel migrates score <= now)
//	ZCOUNT        <list>:delayed  (<now> +inf      not due yet
//	ZCOUNT        <list>:reserved -inf  <now>      reservation expired: retried, so pending
//	ZCOUNT        <list>:reserved (<live> +inf     in flight
//	ZRANGEBYSCORE <list>:delayed  (<now> +inf      the earliest not due yet, with its score
//	              LIMIT 0 1 WITHSCORES
//
// where live is liveAfter(now) + retry_after in score terms. Every band is
// counted directly, so no number is a difference of two reads.
func redisCommands(keys RedisKeys, queues []string, cut cutoffs, now time.Time) [][]string {
	nowScore := strconv.FormatInt(now.Unix(), 10)
	liveScore := strconv.FormatInt(cut.liveAfter(now)+int64(cut.retryAfter/time.Second), 10)

	cmds := make([][]string, 0, len(queues)*redisCmdsPerQueue+redisTransactionCmds)
	cmds = append(cmds, []string{resp.CommandMulti})

	for _, queue := range queues {
		list, delayed := keys.List(queue), keys.Delayed(queue)
		reserved := list + redisReservedSuffix

		cmds = append(
			cmds,
			[]string{resp.CommandLLen, list},
			[]string{resp.CommandZCount, delayed, redisNegInf, nowScore},
			[]string{resp.CommandZCount, delayed, redisExclusive + nowScore, redisPosInf},
			[]string{resp.CommandZCount, reserved, redisNegInf, nowScore},
			[]string{resp.CommandZCount, reserved, redisExclusive + liveScore, redisPosInf},
			[]string{
				resp.CommandZRangeByScore,
				delayed,
				redisExclusive + nowScore,
				redisPosInf,
				resp.ArgLimit,
				"0",
				"1",
				resp.ArgWithScores,
			},
		)
	}

	return append(cmds, []string{resp.CommandExec})
}

// redisDepths reads the replies to redisCommands.
func redisDepths(queues []string, replies []resp.Reply) ([]Depth, error) {
	for _, reply := range replies {
		if reply.Err != nil {
			return nil, reply.Err
		}
	}

	results, ok := replies[len(replies)-1].Value.([]any)
	if !ok || len(results) != len(queues)*redisCmdsPerQueue {
		return nil, fmt.Errorf("%w to EXEC: %v", errRedisReply, replies[len(replies)-1].Value)
	}

	out := make([]Depth, len(queues))
	for index, queue := range queues {
		depth, err := redisDepth(queue, results[index*redisCmdsPerQueue:(index+1)*redisCmdsPerQueue])
		if err != nil {
			return nil, err
		}

		out[index] = depth
	}

	return out, nil
}

func redisDepth(queue string, results []any) (Depth, error) {
	var counts [redisCounts]int64

	for index := range counts {
		num, isInt := results[index].(int64)
		if !isInt {
			return Depth{}, fmt.Errorf("%w %v, want an integer", errRedisReply, results[index])
		}

		counts[index] = num
	}

	nextDue, err := redisNextDue(results[redisCounts])
	if err != nil {
		return Depth{}, err
	}

	ready, due, notDue, expired, inFlight := counts[0], counts[1], counts[2], counts[3], counts[4]

	return Depth{
		Queue:    queue,
		Pending:  ready + due + expired,
		Reserved: inFlight,
		Delayed:  notDue,
		NextDue:  nextDue,
	}, nil
}

func redisNextDue(result any) (time.Time, error) {
	entry, isArray := result.([]any)
	if isArray && len(entry) == 0 {
		return time.Time{}, nil
	}

	if !isArray || len(entry) != 2 {
		return time.Time{}, fmt.Errorf("%w %v, want a member and its score", errRedisReply, result)
	}

	raw, isString := entry[1].(string)
	if !isString {
		return time.Time{}, fmt.Errorf("%w %v, want a score", errRedisReply, entry[1])
	}

	score, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: score %q: %w", errRedisReply, raw, err)
	}

	sec, frac := math.Modf(score)

	return time.Unix(int64(sec), int64(frac*float64(time.Second))).UTC(), nil
}
