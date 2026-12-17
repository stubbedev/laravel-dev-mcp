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
)

var errRedisReply = errors.New("unexpected redis reply")

// redisProbe counts Laravel's three per-queue structures: the ready list
// queues:<q>, the delayed sorted set queues:<q>:delayed scored by the time a
// job becomes due, and the reserved sorted set queues:<q>:reserved scored by
// the time a reservation expires (reserved at + retry_after).
type redisProbe struct {
	store resp.Store
	keys  RedisKeys
	cut   cutoffs
}

// RedisKeys names a redis queue connection's keys, under the prefix its
// redis connection puts in front of every key.
type RedisKeys struct {
	prefix string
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

// OpenRedis is the store a redis queue's lists live in and the names of its
// keys, as dbconn.OpenRedis resolves its redis connection. The caller owns
// the store and must Close it.
//
//nolint:ireturn // a standalone server or a cluster, as the app configures the connection
func (c Connection) OpenRedis(p *laravel.Project) (resp.Store, RedisKeys, error) {
	redis, err := dbconn.OpenRedis(p, c.redisConnection())
	if err != nil {
		return nil, RedisKeys{prefix: ""}, err //nolint:wrapcheck // OpenRedis names the connection
	}

	return redis.Store, RedisKeys{prefix: redis.Prefix}, nil
}

func (c Connection) redisConnection() string {
	return cmp.Or(laravel.ScalarString(c.config[laravel.ConnectionKey]), defaultRedisConnection)
}

//nolint:ireturn // a standalone server or a cluster, as the app configures the connection
func (c Connection) resolveRedis(p *laravel.Project) (resp.Store, RedisKeys) {
	store, keys, err := c.OpenRedis(p)
	if err != nil {
		return failedStore{err: err}, keys
	}

	return store, keys
}

// failedStore is a redis connection whose config laraveld cannot connect
// with: every call fails with why.
type failedStore struct {
	err error
}

func (f failedStore) Transact(context.Context, [][]string) ([]any, error) { return nil, f.err }

func (f failedStore) Primaries(context.Context) ([]resp.Target, error) { return nil, f.err }

func (failedStore) Close() error { return nil }

func openRedisProbe(p *laravel.Project, conn Connection) *redisProbe {
	store, keys := conn.resolveRedis(p)

	return &redisProbe{store: store, keys: keys, cut: conn.cut}
}

// Depths reads every queue's counts in as few MULTI/EXEC transactions as the
// store allows, so the numbers of one hash slot come from one instant: on a
// single server one transaction in a single round trip, on a cluster one per
// hash slot, pipelined per primary.
func (r *redisProbe) Depths(ctx context.Context, queues []string, now time.Time) ([]Depth, error) {
	if len(queues) == 0 {
		return []Depth{}, nil
	}

	results, err := r.store.Transact(ctx, redisCommands(r.keys, queues, r.cut, now))
	if err != nil {
		return nil, fmt.Errorf("read redis queue depths: %w", err)
	}

	return redisDepths(queues, results)
}

// Close closes the store's connections.
func (r *redisProbe) Close() error {
	err := r.store.Close()
	if err != nil {
		return fmt.Errorf("close the redis queue connection: %w", err)
	}

	return nil
}

// redisCommands builds five counts and the next due time per queue. Per
// queue:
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

	cmds := make([][]string, 0, len(queues)*redisCmdsPerQueue)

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

	return cmds
}

// redisDepths reads the results of redisCommands.
func redisDepths(queues []string, results []any) ([]Depth, error) {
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
