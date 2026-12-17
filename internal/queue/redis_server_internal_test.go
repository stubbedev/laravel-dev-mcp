package queue

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/resp"
)

const (
	redisAddrEnv       = "LARAVELD_TEST_REDIS_ADDR"
	redisServerDB      = 1
	redisPrefixPattern = "laraveld_test_%s_"
	redisKeysLimit     = 1_000
	laravelNotify      = ":notify"
	laravelJobPattern  = `{"uuid":"%s","attempts":0}`
	cmdEval            = "EVAL"
	cmdDel             = "DEL"
	cmdACL             = "ACL"
	aclSetUser         = "SETUSER"
	aclDelUser         = "DELUSER"
	noConfigSetUser    = "laraveld-test-no-config-set"
	noConfigSetPass    = "laraveld-test-password" //nolint:gosec // a throwaway ACL user the test creates and deletes

	laravelPushScript = `redis.call('rpush', KEYS[1], ARGV[1])
redis.call('rpush', KEYS[2], 1)`
	laravelLaterScript = `redis.call('zadd', KEYS[1], ARGV[1], ARGV[2])`
	laravelPopScript   = `local job = redis.call('lpop', KEYS[1])
local reserved = false

if(job ~= false) then
    reserved = cjson.decode(job)
    reserved['attempts'] = reserved['attempts'] + 1
    reserved = cjson.encode(reserved)
    redis.call('zadd', KEYS[2], ARGV[1], reserved)
    redis.call('lpop', KEYS[3])
end

return {job, reserved}`
)

type redisServer struct {
	target resp.Target
	prefix string
	admin  *resp.Conn
}

func startRedisServer(t *testing.T) redisServer {
	t.Helper()

	target := resp.Target{
		Network:  resp.NetworkTCP,
		Addr:     envOrSkip(t, redisAddrEnv),
		Username: "",
		Password: "",
		DB:       redisServerDB,
	}

	admin, err := resp.Dial(t.Context(), target)
	if err != nil {
		t.Fatalf("%s: %v", redisAddrEnv, err)
	}

	server := redisServer{target: target, prefix: fmt.Sprintf(redisPrefixPattern, rand.Text()), admin: admin}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()

		server.deleteKeys(ctx, t)

		_ = admin.Close()
	})

	return server
}

func (s redisServer) deleteKeys(ctx context.Context, t *testing.T) {
	t.Helper()

	keys, err := s.admin.Scan(ctx, resp.GlobEscape(s.prefix)+"*", redisKeysLimit)
	if err != nil {
		t.Errorf("list the test's keys: %v", err)

		return
	}

	if len(keys) == 0 {
		return
	}

	_, err = s.admin.Cmd(ctx, append([]string{cmdDel}, keys...)...)
	if err != nil {
		t.Errorf("delete the test's keys: %v", err)
	}
}

func (s redisServer) cmd(t *testing.T, args ...string) any {
	t.Helper()

	reply, err := s.admin.Cmd(t.Context(), args...)
	if err != nil {
		t.Fatalf("%s: %v", strings.Join(args, " "), err)
	}

	return reply
}

func (s redisServer) keyspaceEvents(t *testing.T) string {
	t.Helper()

	value, err := configValue(s.cmd(t, resp.CommandConfig, resp.ConfigGet, resp.NotifyKeyspaceEvents))
	if err != nil {
		t.Fatal(err)
	}

	return value
}

func (s redisServer) setKeyspaceEvents(t *testing.T, value string) {
	t.Helper()

	original := s.keyspaceEvents(t)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()

		_, err := s.admin.Cmd(ctx, resp.CommandConfig, resp.ConfigSet, resp.NotifyKeyspaceEvents, original)
		if err != nil {
			t.Errorf("restore %s: %v", resp.NotifyKeyspaceEvents, err)
		}
	})

	s.cmd(t, resp.CommandConfig, resp.ConfigSet, resp.NotifyKeyspaceEvents, value)
}

func (s redisServer) keys() RedisKeys { return RedisKeys{prefix: s.prefix} }

func score(offset int) string { return strconv.Itoa(testNow + offset) }

func laravelJob() string { return fmt.Sprintf(laravelJobPattern, rand.Text()) }

func (s redisServer) push(t *testing.T, queue string) {
	t.Helper()

	list := s.keys().List(queue)
	s.cmd(t, cmdEval, laravelPushScript, "2", list, list+laravelNotify, laravelJob())
}

func (s redisServer) later(t *testing.T, queue string, offset int) {
	t.Helper()

	s.cmd(t, cmdEval, laravelLaterScript, "1", s.keys().Delayed(queue), score(offset), laravelJob())
}

func (s redisServer) pop(t *testing.T, queue string, expiresOffset int) {
	t.Helper()

	list := s.keys().List(queue)
	s.cmd(t, cmdEval, laravelPopScript, "3", list, list+redisReservedSuffix, list+laravelNotify, score(expiresOffset))
}

func TestRedisServerDepthsOfLaravelsKeys(t *testing.T) {
	t.Parallel()

	server := startRedisServer(t)

	for range 4 {
		server.push(t, testQueue)
	}

	server.pop(t, testQueue, 30)
	server.pop(t, testQueue, 0)
	server.later(t, testQueue, -5)
	server.later(t, testQueue, 60)
	server.push(t, testHashTagged)

	probe := newTestProbe(t, redisProjectOn(t, server.target, server.prefix, "90"), testRedisConn)

	wantDepths(t, probe, []string{testEmptyQueue, testQueue, testHashTagged}, []Depth{
		{Queue: testEmptyQueue, Pending: 0, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
		{Queue: testQueue, Pending: 4, Reserved: 1, Delayed: 1, NextDue: testTime().Add(time.Minute).UTC()},
		{Queue: testHashTagged, Pending: 1, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
	})
}

func redisServerWake(t *testing.T, server redisServer, target resp.Target) wakeRun {
	t.Helper()

	project := redisProjectOn(t, target, server.prefix, "90")

	conn := resolvedWorker(t, project, testRedisConn)

	return runWake(t, clock.System{}, testClaims(t, t.TempDir(), os.Getpid()), func(deps WakeDeps) *Wake {
		wake, ok := NewWake(project, conn, watchedQueues(), deps)
		if !ok {
			t.Fatalf("NewWake(%s) = false, want a wake", testRedisConn)
		}

		return wake
	})
}

//nolint:paralleltest // sets the server-wide notify-keyspace-events
func TestRedisServerWakeTurnsNotificationsOnAndSeesLaravelPushes(t *testing.T) {
	server := startRedisServer(t)
	server.setKeyspaceEvents(t, "")

	run := redisServerWake(t, server, server.target)
	run.wantWake(t, watchedQueues())

	if got := server.keyspaceEvents(t); missingFlags(got) != "" {
		t.Errorf("%s = %q, want it to hold %s and %s", resp.NotifyKeyspaceEvents, got, resp.EventsKeyspace, classFlags)
	}

	server.push(t, testQueue)
	run.wantWake(t, []string{testQueue})

	server.later(t, testHashTagged, 60)
	run.wantWake(t, []string{testHashTagged})

	server.pop(t, testQueue, 90)
	server.push(t, testOtherQueue)
	run.wantNoWake(t, 2*WakeCoalesce)

	run.stop(t)
	run.wantReleased(t, "restored")

	if got := server.keyspaceEvents(t); got != "" {
		t.Errorf("%s = %q after the wake ended, want it restored to %q", resp.NotifyKeyspaceEvents, got, "")
	}
}

//nolint:paralleltest // sets the server-wide notify-keyspace-events and ACL users
func TestRedisServerWakeUnavailableWithoutConfigSet(t *testing.T) {
	server := startRedisServer(t)
	server.setKeyspaceEvents(t, "")
	server.cmd(t, cmdACL, aclSetUser, noConfigSetUser, "reset", "on", ">"+noConfigSetPass,
		"~*", "&*", "+@all", "-config|set")

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()

		_, err := server.admin.Cmd(ctx, cmdACL, aclDelUser, noConfigSetUser)
		if err != nil {
			t.Errorf("delete ACL user %s: %v", noConfigSetUser, err)
		}
	})

	limited := server.target
	limited.Username, limited.Password = noConfigSetUser, noConfigSetPass

	redisServerWake(t, server, limited).wantUnavailable(t)

	if got := server.keyspaceEvents(t); got != "" {
		t.Errorf("%s = %q after a refused CONFIG SET, want it unchanged", resp.NotifyKeyspaceEvents, got)
	}
}
