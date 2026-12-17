package cli

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/clock/clocktest"
	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel/dbconn"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/queue/scaling"
	"github.com/stubbedev/laraveld/internal/resp"
	"github.com/stubbedev/laraveld/internal/resp/resptest"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/testnet"
	"github.com/stubbedev/laraveld/internal/testwait"
)

const (
	testQueuePoll   = 50 * time.Millisecond
	testJobs        = 25
	testMaxWorkers  = 3
	testRedisList   = "queues:" + adHocGroup
	testRedisDelay  = testRedisList + ":delayed"
	testLongPoll    = time.Minute
	testDelay       = 2 * time.Second
	testEpoch       = 1_800_000_000
	testWorkerEcho  = `echo "$LARAVELD $*"; exec sleep 300`
	testWorkerName  = "worker"
	testRedisConfig = "redis"
	testBurst       = 3
	testPackageJSON = "package.json"
	testQueuesFrom  = testPackageJSON + "#/queues/big"
	queuesFromFlag  = "queues-from"
)

type queueEvent struct {
	Event      queue.EventKind `json:"event"`
	Connection string          `json:"connection"`
	Scaling    scaling.Mode    `json:"scaling"`
	Workers    *int            `json:"workers"`
	Draining   int             `json:"draining"`
	Pending    *int64          `json:"pending"`
	Delayed    int64           `json:"delayed"`
	Name       string          `json:"name"`
}

func queueApp(t *testing.T, redisPort string) string {
	t.Helper()

	return queueAppPolling(t, redisPort, testQueuePoll)
}

func queueAppPolling(t *testing.T, redisPort string, poll time.Duration) string {
	t.Helper()

	root := watchedApp(t)

	testfs.Mkdir(t, filepath.Join(root, "config"))
	testfs.Write(t, filepath.Join(root, "config", "queue.php"),
		`<?php return ['default' => '`+testRedisConfig+`', 'connections' => ['`+testRedisConfig+
			`' => ['driver' => 'redis', 'connection' => 'default', 'queue' => '`+adHocGroup+`']]];`)
	testfs.Write(t, filepath.Join(root, "config", "database.php"),
		`<?php return ['redis' => ['default' => ['host' => '`+serve.DefaultHost+`', 'port' => '`+redisPort+`']]];`)

	worker, err := json.Marshal(devconfig.Command{"sh", "-c", testWorkerEcho, testWorkerName})
	if err != nil {
		t.Fatal(err)
	}

	testfs.Write(t, filepath.Join(root, devconfig.FileName), "queue:\n  worker: "+string(worker)+"\n  groups:\n"+
		"    "+adHocGroup+":\n      max: "+strconv.Itoa(testMaxWorkers)+"\n      jobs_per_worker: 10\n"+
		"      poll: "+poll.String()+"\n      cooldown: 2\n"+
		"    mail:\n      queues: [mail]\n")

	return root
}

func (r *liveRun) queueEvent() queueEvent {
	r.t.Helper()

	var event queueEvent

	line := r.line()

	err := json.Unmarshal([]byte(line), &event)
	if err != nil {
		r.t.Fatalf("stdout line %q is not a queue event: %v", line, err)
	}

	return event
}

func (r *liveRun) untilStatus(done func(queueEvent) bool) map[queue.EventKind]int {
	r.t.Helper()

	counts := map[queue.EventKind]int{}

	for {
		event := r.queueEvent()
		counts[event.Event]++

		if event.Event == queue.EventStatus && done(event) {
			return counts
		}
	}
}

func TestQueueScalesUpToTheBacklogAndDrainsToZero(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.RPush(testRedisList, slices.Repeat([]string{"{}"}, testJobs)...)

	root := queueApp(t, srv.Port())
	live := startRun(t, "-C", root, jsonArg, queueName, adHocGroup, "--"+noWatchFlag, testGrace)

	up := live.untilStatus(func(e queueEvent) bool { return *e.Workers == testMaxWorkers && *e.Pending == testJobs })
	if up[queue.EventWorkerStarted] != testMaxWorkers {
		t.Fatalf("events up to %d workers: %v", testMaxWorkers, up)
	}

	srv.Del(testRedisList)

	down := live.untilStatus(func(e queueEvent) bool { return *e.Workers == 0 })
	if down[queue.EventWorkerDraining] != testMaxWorkers || down[queue.EventWorkerExited] != testMaxWorkers ||
		down[queue.EventWorkerStarted] != 0 {
		t.Fatalf("events down to 0 workers: %v", down)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	_, marker, _ := strings.Cut(childMarker, "=")
	if want := marker + " queue:work " + testRedisConfig + " --queue=" + adHocGroup + " "; !strings.Contains(
		live.stderr.String(), want) {
		t.Fatalf("stderr %q has no worker started as %q", live.stderr, want)
	}
}

func TestQueueReportsAProbeErrorOnce(t *testing.T) {
	t.Parallel()

	port := strconv.Itoa(testnet.FreePort(t))

	live := startRun(t, "-C", queueApp(t, port), queueName, adHocGroup, "--"+noWatchFlag, testGrace)

	awaitStderr(t, live, port)

	time.Sleep(5 * testQueuePoll)

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	if got := strings.Count(live.stderr.String(), statusPrefix+queueName+": read redis queue depths"); got != 1 {
		t.Fatalf("stderr reports the probe error %d times, want once: %s", got, live.stderr)
	}

	if got := strings.Count(live.stderr.String(), statusPrefix+queueName+": watch redis for pushes"); got > 1 {
		t.Fatalf("stderr reports the lost subscription %d times, want at most once: %s", got, live.stderr)
	}
}

func TestQueueSaysWhyItHasNothingToRun(t *testing.T) {
	t.Parallel()

	root := watchedApp(t)
	testfs.Mkdir(t, filepath.Join(root, "config"))
	testfs.Write(t, filepath.Join(root, "config", "queue.php"),
		`<?php return ['default' => 'later', 'connections' => ['later' => ['driver' => 'deferred']]];`)

	got := runFake(t, "-C", root, queueName)
	if got.exit != exitFailure ||
		!strings.Contains(got.stderr, errNothingToRun.Error()+`: queue connection "later" uses `+
			`the deferred driver, which runs each job after the response is sent`) {
		t.Fatalf("exit = %d, stderr = %s; want %d and why nothing runs", got.exit, got.stderr, exitFailure)
	}
}

func fixedQueueApp(t *testing.T) string {
	t.Helper()

	return fixedQueueAppWith(t, "    "+adHocGroup+":\n      min: 2\n      max: 3\n      poll: 1s\n"+
		"    "+mailGroup+":\n      queues: [mail]\n")
}

// fixedQueueAppWith is an app whose queue connection runs fixed workers, with
// groups as the queue.groups of its laraveld.yaml.
func fixedQueueAppWith(t *testing.T, groups string) string {
	t.Helper()

	root := watchedApp(t)

	testfs.Mkdir(t, filepath.Join(root, "config"))
	testfs.Write(t, filepath.Join(root, "config", "queue.php"),
		`<?php return ['default' => 'rabbit', 'connections' => ['rabbit' => ['driver' => 'rabbitmq']]];`)

	worker, err := json.Marshal(devconfig.Command{"sh", "-c", testWorkerEcho, testWorkerName})
	if err != nil {
		t.Fatal(err)
	}

	testfs.Write(t, filepath.Join(root, devconfig.FileName), "queue:\n  worker: "+string(worker)+"\n  groups:\n"+groups)

	return root
}

// fixedStatuses is, by part name, the first status with running workers of
// as many groups as groups says.
func fixedStatuses(live *liveRun, groups int) map[string]queueEvent {
	running := map[string]queueEvent{}
	for len(running) < groups {
		event := live.queueEvent()
		if event.Event == queue.EventStatus && *event.Workers > 0 && event.Draining == 0 {
			running[event.Name] = event
		}
	}

	return running
}

func TestQueueRunsFixedWorkersOnADriverWithoutAProbe(t *testing.T) {
	t.Parallel()

	live := startRun(t, "-C", fixedQueueApp(t), jsonArg, queueName, testGrace)

	running := fixedStatuses(live, 2)

	for name, want := range map[string]int{stack.QueuePartName(adHocGroup): 2, stack.QueuePartName(mailGroup): 1} {
		if got := running[name]; *got.Workers != want || got.Scaling != scaling.Fixed || got.Pending != nil {
			t.Errorf("%s status %+v, want %d fixed workers and no backlog", name, got, want)
		}
	}

	awaitStderr(t, live, `queue connection "rabbit" uses the rabbitmq driver, which has no probe in laraveld`)
	awaitStderr(t, live, "group "+adHocGroup+" sets max, poll, which have no effect with fixed workers")

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	if strings.Contains(live.stderr.String(), "group "+mailGroup+" sets") {
		t.Fatalf("stderr %s warns about the group that sets no autoscaling setting", live.stderr)
	}
}

func TestQueueRestartsFixedWorkersOnACodeChange(t *testing.T) {
	t.Parallel()

	root := fixedQueueApp(t)
	live := startRun(t, "-C", root, jsonArg, queueName, mailGroup, testGrace)

	live.untilStatus(func(e queueEvent) bool { return *e.Workers == 1 })

	testfs.Write(t, filepath.Join(root, changedPath), "<?php\n")

	replaced := live.untilStatus(func(e queueEvent) bool { return *e.Workers == 1 && e.Draining == 0 })
	if replaced[queue.EventWorkerDraining] != 1 || replaced[queue.EventWorkerStarted] != 1 {
		t.Fatalf("events after the change: %v, want the worker drained and one started", replaced)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

func TestQueueStartsWorkersOnTheQueuesOfQueuesFrom(t *testing.T) {
	t.Parallel()

	root := fixedQueueAppWith(t, "    big:\n      queues_from: "+testQueuesFrom+"\n")
	testfs.Write(t, filepath.Join(root, testPackageJSON), `{"queues": {"big": ["high", "low"]}}`)

	for _, args := range [][]string{{"big"}, {"--" + queuesFromFlag, testQueuesFrom}} {
		live := startRun(t, slices.Concat([]string{"-C", root, jsonArg, queueName, testGrace}, args)...)

		live.untilStatus(func(e queueEvent) bool { return *e.Workers == 1 })
		awaitStderr(t, live, " queue:work rabbit --queue=high,low ")

		if exit := live.stop(); exit != exitOK {
			t.Fatalf("%v: exit = %d, want %d; stderr: %s", args, exit, exitOK, live.stderr)
		}
	}
}

func TestQueueReportsAQueuesFromItCannotRead(t *testing.T) {
	t.Parallel()

	root := fixedQueueAppWith(t, "    big:\n      queues_from: "+testQueuesFrom+"\n")

	got := runFake(t, "-C", root, queueName)
	if got.exit != exitUsage || !strings.Contains(got.stderr, "/queue/groups/big/queues_from: read "+testPackageJSON) {
		t.Errorf("exit = %d, stderr = %q; want %d naming the group's queues_from", got.exit, got.stderr, exitUsage)
	}

	got = runFake(
		t,
		"-C",
		fixedQueueAppWith(t, "    "+mailGroup+":\n      queues: [mail]\n"),
		queueName,
		"--"+queuesFromFlag,
		testQueuesFrom,
	)
	if got.exit != exitUsage || !strings.Contains(got.stderr, "--"+queuesFromFlag+": read "+testPackageJSON) {
		t.Errorf("exit = %d, stderr = %q; want %d naming --%s", got.exit, got.stderr, exitUsage, queuesFromFlag)
	}
}

func TestQueueUnknownGroupIsNotFound(t *testing.T) {
	t.Parallel()

	got := runFake(t, "-C", queueApp(t, "1"), queueName, "nope")
	if got.exit != exitNotFound {
		t.Fatalf("exit = %d, want %d; stderr = %s", got.exit, exitNotFound, got.stderr)
	}

	for _, name := range []string{"nope", adHocGroup, mailGroup} {
		if !strings.Contains(got.stderr, name) {
			t.Errorf("stderr %q does not name %s", got.stderr, name)
		}
	}
}

func TestQueueUsageErrors(t *testing.T) {
	t.Parallel()

	root := queueApp(t, "1")

	for _, args := range [][]string{
		{queueName, adHocGroup, "--" + maxFlag, "2"},
		{queueName, "--" + graceFlag + "=-1s"},
		{queueName, "--" + maxFlag, "0"},
		{queueName, "--" + minFlag, "2", "--" + maxFlag, "1"},
	} {
		got := runFake(t, append([]string{"-C", root}, args...)...)
		if got.exit != exitUsage {
			t.Errorf("%v: exit = %d, want %d; stderr = %s", args, got.exit, exitUsage, got.stderr)
		}
	}
}

func TestQueueAdHocFlagsSetEveryGroupSetting(t *testing.T) {
	t.Parallel()

	flags := newQueueFlags()
	set := pflag.NewFlagSet(queueName, pflag.ContinueOnError)
	flags.register(set)

	err := set.Parse([]string{
		"--queues", "a,b", "--queues-from", testQueuesFrom, "--min", "1", "--max", "4", "--jobs-per-worker", "2",
		"--poll", "1s", "--cooldown", "4", "--memory", "512", "--timeout", "1h", "--tries", "3", "--sleep", "2s",
		"--max-time", "2m", "--verbose",
	})
	if err != nil {
		t.Fatal(err)
	}

	maxTime := devconfig.Seconds(2 * time.Minute)
	want := devconfig.Group{
		Queues:        []string{"a", "b"},
		QueuesFrom:    testQueuesFrom,
		Min:           1,
		Max:           4,
		JobsPerWorker: 2,
		Poll:          devconfig.Duration(time.Second),
		Cooldown:      4,
		Memory:        512,
		Timeout:       devconfig.Seconds(time.Hour),
		Tries:         3,
		Sleep:         devconfig.Seconds(2 * time.Second),
		MaxTime:       &maxTime,
		Verbose:       true,
	}

	if !reflect.DeepEqual(flags.group, want) {
		t.Errorf("ad-hoc group = %+v, want %+v", flags.group, want)
	}

	if len(flags.adHocGiven(set)) != len(devconfig.GroupSettings(&want)) {
		t.Errorf("given %v, want every group setting", flagList(flags.adHocGiven(set)))
	}
}

func TestQueueAdHocErrorsNameTheFlag(t *testing.T) {
	t.Parallel()

	root := queueApp(t, "1")

	cases := []struct {
		flag, value string
		groups      []string
	}{
		{flag: "memory", value: "0", groups: nil},
		{flag: "sleep", value: "1500ms", groups: nil},
		{flag: "max-time", value: "-1s", groups: nil},
		{flag: "poll", value: "0s", groups: nil},
		{flag: queuesFlag, value: "a,,b", groups: nil},
		{flag: queuesFromFlag, value: testPackageJSON, groups: nil},
		{flag: minFlag, value: "2", groups: nil},
		{flag: "tries", value: "2", groups: []string{adHocGroup}},
	}

	for _, misuse := range cases {
		args := slices.Concat(
			[]string{"-C", root, queueName},
			misuse.groups,
			[]string{"--" + misuse.flag, misuse.value},
		)

		got := runFake(t, args...)
		if got.exit != exitUsage || !strings.Contains(got.stderr, "--"+misuse.flag) ||
			strings.Contains(got.stderr, devconfig.FileName) {
			t.Errorf(
				"%v: exit = %d, stderr = %q; want %d naming --%s",
				args,
				got.exit,
				got.stderr,
				exitUsage,
				misuse.flag,
			)
		}
	}
}

func TestSelectGroups(t *testing.T) {
	t.Parallel()

	names := func(groups []namedGroup) []string {
		out := make([]string, len(groups))
		for i, group := range groups {
			out[i] = group.name
		}

		return out
	}

	none := devconfig.Queue{Connection: "", Worker: nil, Wake: false, Groups: nil}

	got, err := selectGroups(nil, none)
	if err != nil || !slices.Equal(names(got), []string{adHocGroup}) || got[0].cfg.Max != devconfig.DefaultGroup().Max {
		t.Fatalf("no groups configured: %v, %v; want the default group", got, err)
	}

	configured := none
	configured.Groups = map[string]devconfig.Group{
		mailGroup: devconfig.DefaultGroup(),
		"bulk":    devconfig.DefaultGroup(),
	}

	got, err = selectGroups(nil, configured)
	if err != nil || !slices.Equal(names(got), []string{"bulk", mailGroup}) {
		t.Fatalf("all configured: %v, %v; want bulk and mail", names(got), err)
	}

	got, err = selectGroups([]string{mailGroup, mailGroup}, configured)
	if err != nil || !slices.Equal(names(got), []string{mailGroup}) {
		t.Fatalf("mail twice: %v, %v; want mail once", names(got), err)
	}
}

func TestQueueStartsAWorkerWhenAJobIsPushed(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	root := queueAppPolling(t, srv.Port(), testLongPoll)
	live := startRun(t, "-C", root, jsonArg, queueName, adHocGroup, "--"+noWatchFlag, testGrace)

	live.untilStatus(func(e queueEvent) bool { return *e.Workers == 0 })

	pushed := time.Now()

	srv.RPush(testRedisList, "{}")

	up := live.untilStatus(func(e queueEvent) bool { return *e.Workers == 1 })
	if elapsed := time.Since(pushed); up[queue.EventWorkerStarted] != 1 || elapsed >= testLongPoll {
		t.Fatalf("events up to 1 worker: %v after %v; want one worker started before the %v poll",
			up, elapsed, testLongPoll)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

func TestQueuePollsWhenRedisRefusesKeyspaceNotifications(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.RefuseConfigSet()

	live := startRun(t, "-C", queueApp(t, srv.Port()), jsonArg, queueName, adHocGroup, "--"+noWatchFlag, testGrace)

	live.untilStatus(func(e queueEvent) bool { return *e.Workers == 0 })

	awaitStderr(t, live, resp.NotifyKeyspaceEvents)

	srv.RPush(testRedisList, "{}")

	up := live.untilStatus(func(e queueEvent) bool { return *e.Workers == 1 })
	if up[queue.EventWorkerStarted] != 1 {
		t.Fatalf("events up to 1 worker: %v", up)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	if got := strings.Count(live.stderr.String(), resp.NotifyKeyspaceEvents); got != 1 {
		t.Fatalf("stderr names %s %d times, want once: %s", resp.NotifyKeyspaceEvents, got, live.stderr)
	}
}

func TestUpRunsEveryQueueGroupOnOneConnection(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.RefuseConfigSet()

	live := startRun(t, "-C", queueApp(t, srv.Port()), jsonArg, upName, "--"+onlyFlag, queueName)

	groups := map[string]bool{}
	for len(groups) < 2 {
		if event := live.queueEvent(); event.Event == queue.EventStatus {
			groups[event.Name] = true
		}
	}

	if !groups[stack.QueuePartName(adHocGroup)] || !groups[stack.QueuePartName(mailGroup)] {
		t.Fatalf("status events of %v, want both queue groups", groups)
	}

	awaitStderr(t, live, resp.NotifyKeyspaceEvents)
	time.Sleep(5 * testQueuePoll)

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	if got := strings.Count(live.stderr.String(), resp.NotifyKeyspaceEvents); got != 1 {
		t.Fatalf("stderr names %s %d times, want once for the one connection: %s",
			resp.NotifyKeyspaceEvents, got, live.stderr)
	}
}

func TestQueueStartsAWorkerWhenADelayedJobFallsDue(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	root := queueAppPolling(t, srv.Port(), time.Second)
	fake := clocktest.New(time.Unix(testEpoch, 0).UTC())
	due := fake.Now().Add(testDelay)

	srv.ZAdd(testRedisDelay, float64(due.Unix()), "{}")

	live := startQueueOn(t, fake, root)

	idle := live.untilStatus(func(e queueEvent) bool { return e.Delayed == 1 })
	if idle[queue.EventWorkerStarted] != 0 {
		t.Fatalf("events before the job is due: %v, want no worker started", idle)
	}

	fake.AwaitEarliest(t, due)
	fake.Advance(testDelay)

	up := live.untilStatus(func(e queueEvent) bool { return *e.Workers == 1 })
	if up[queue.EventWorkerStarted] != 1 {
		t.Fatalf("events once the job is due: %v, want one worker started", up)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

func startQueueOn(t *testing.T, fake *clocktest.Fake, root string) *liveRun {
	t.Helper()

	return startRunOn(t, fake, map[string]string{pathVar: os.Getenv(pathVar)}, "-C", root, jsonArg, queueName,
		adHocGroup, "--"+noWatchFlag, testGrace)
}

func awaitSubscribed(t *testing.T, srv *resptest.Server) {
	t.Helper()

	testwait.Untilf(t, func() bool { return srv.Subscriptions() > 0 }, "the queue part subscribes to pushes")
}

func TestQueueCoalescesPushesIntoOneWakeOnTheClock(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	fake := clocktest.New(time.Unix(testEpoch, 0).UTC())
	live := startQueueOn(t, fake, queueAppPolling(t, srv.Port(), testLongPoll))

	live.untilStatus(func(e queueEvent) bool { return *e.Workers == 0 })
	awaitSubscribed(t, srv)

	for range testBurst {
		srv.RPush(testRedisList, "{}")
	}

	fake.AwaitEarliest(t, fake.Now().Add(queue.WakeCoalesce))
	fake.Advance(queue.WakeCoalesce)

	var first queueEvent

	woken := live.untilStatus(func(e queueEvent) bool {
		first = e

		return *e.Pending > 0
	})
	if *first.Pending != testBurst || woken[queue.EventWorkerStarted] != 1 {
		t.Fatalf("first status after the pushes reads %d pending with events %v; want the burst of %d in one wake "+
			"starting one worker", *first.Pending, woken, testBurst)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

func TestQueueWakesAgainAfterTheSubscriptionIsLostAndTheBackoffPasses(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	fake := clocktest.New(time.Unix(testEpoch, 0).UTC())
	live := startQueueOn(t, fake, queueAppPolling(t, srv.Port(), testLongPoll))

	live.untilStatus(func(e queueEvent) bool { return *e.Workers == 0 })
	awaitSubscribed(t, srv)

	srv.DropConnections()
	awaitStderr(t, live, wakeLost)
	fake.AwaitEarliest(t, fake.Now().Add(clock.Backoff(1)))

	srv.RPush(testRedisList, "{}")
	fake.Advance(clock.Backoff(1))

	woken := live.untilStatus(func(e queueEvent) bool { return *e.Pending == 1 })
	if woken[queue.EventWorkerStarted] != 1 {
		t.Fatalf("events once the subscription is back: %v, want one worker started", woken)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

const testFailoverConfig = "failover"

// failoverQueueApp is an app whose queue connection fails over from redis,
// on the server at redisPort, to the database queue of an sqlite file with
// dbJobs jobs on the default queue, then to sync.
func failoverQueueApp(t *testing.T, redisPort string, dbJobs int) string {
	t.Helper()

	root := queueAppPolling(t, redisPort, testQueuePoll)
	path := filepath.Join(t.TempDir(), "database.sqlite")

	jobs, err := sql.Open(string(dbconn.SQLite), path)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = jobs.Close() })

	stmts := make([]string, 0, 1+dbJobs)
	stmts = append(stmts,
		`CREATE TABLE "jobs" ("id" integer primary key autoincrement not null, "queue" varchar not null, `+
			`"payload" text not null, "attempts" integer not null, "reserved_at" integer, `+
			`"available_at" integer not null, "created_at" integer not null)`,
	)

	for range dbJobs {
		stmts = append(stmts, `INSERT INTO "jobs" ("queue", "payload", "attempts", "available_at", "created_at") `+
			`VALUES ('`+adHocGroup+`', '{}', 0, 0, 0)`)
	}

	for _, stmt := range stmts {
		_, err = jobs.ExecContext(t.Context(), stmt)
		if err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	testfs.Write(t, filepath.Join(root, "config", "queue.php"), `<?php return ['default' => '`+testFailoverConfig+
		`', 'connections' => ['`+testFailoverConfig+`' => ['driver' => 'failover', 'connections' => ['`+
		testRedisConfig+`', 'database', 'sync']], '`+testRedisConfig+`' => ['driver' => 'redis', `+
		`'connection' => 'default', 'queue' => '`+adHocGroup+`'], 'database' => ['driver' => 'database', `+
		`'connection' => 'sqlite'], 'sync' => ['driver' => 'sync']]];`)
	testfs.Write(t, filepath.Join(root, "config", "database.php"),
		`<?php return ['connections' => ['sqlite' => ['driver' => 'sqlite', 'database' => '`+path+`']], `+
			`'redis' => ['default' => ['host' => '`+serve.DefaultHost+`', 'port' => '`+redisPort+`']]];`)

	return root
}

// connectionTarget is the autoscaled workers and pending jobs a part on
// connection reaches.
type connectionTarget struct {
	connection string
	workers    int
	pending    int64
}

func (c connectionTarget) reached(t *testing.T, event queueEvent) bool {
	t.Helper()

	if event.Event != queue.EventStatus || *event.Workers != c.workers || *event.Pending != c.pending {
		return false
	}

	if event.Connection != c.connection || event.Scaling != scaling.Auto {
		t.Fatalf("status %+v, want autoscaled workers on %s", event, c.connection)
	}

	return true
}

func TestQueueRunsAFailoverConnectionsGroupsOnEachOfItsConnections(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.RefuseConfigSet()
	srv.RPush(testRedisList, slices.Repeat([]string{"{}"}, testJobs)...)

	app := fakeApp{
		root: failoverQueueApp(t, srv.Port(), 1), log: "",
		environ: map[string]string{pathVar: os.Getenv(pathVar), rundir.StateHomeEnv: t.TempDir()},
	}
	live := startRunWith(t, app.environ, "-C", app.root, jsonArg, queueName, adHocGroup, "--"+noWatchFlag, testGrace)

	want := map[string]connectionTarget{
		stack.QueuePartName(adHocGroup) + ":" + testRedisConfig: {testRedisConfig, testMaxWorkers, testJobs},
		stack.QueuePartName(adHocGroup) + ":database":           {"database", 1, 1},
	}

	for done := map[string]bool{}; len(done) < len(want); {
		event := live.queueEvent()

		expect, ok := want[event.Name]
		if !ok {
			t.Fatalf("event of part %q, want one of %v", event.Name, want)
		}

		if expect.reached(t, event) {
			done[event.Name] = true
		}
	}

	for _, part := range app.status(t) {
		if expect := want[part.Name]; part.QueueCounts == nil || part.Connection != expect.connection {
			t.Errorf("status of %s = %+v, want its connection %q", part.Name, part.QueueCounts, expect.connection)
		}
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	for _, conn := range []string{testRedisConfig, "database"} {
		if want := " queue:work " + conn + " --queue=" + adHocGroup + " "; !strings.Contains(
			live.stderr.String(),
			want,
		) {
			t.Errorf("stderr %q has no worker started as %q", live.stderr, want)
		}
	}
}

type configRoutes struct {
	Queue routedQueue `json:"queue"`
}

type routedQueue struct {
	Routes []queue.Route `json:"routes"`
}

func TestConfigReportsTheConnectionsOfAFailoverConnection(t *testing.T) {
	t.Parallel()

	got := runFake(t, "-C", failoverQueueApp(t, "1", 0), jsonArg, configName)
	if got.exit != exitOK {
		t.Fatalf("exit = %d, stderr = %s", got.exit, got.stderr)
	}

	var out configRoutes

	err := json.Unmarshal([]byte(got.stdout), &out)
	if err != nil {
		t.Fatalf("decode %s: %v", got.stdout, err)
	}

	want := []string{testRedisConfig + ":redis:autoscaled", "database:database:autoscaled", "sync:sync:none"}

	routes := make([]string, len(out.Queue.Routes))
	for i, route := range out.Queue.Routes {
		routes[i] = route.Connection + ":" + string(route.Driver) + ":" + string(route.Scaling)
	}

	if !slices.Equal(routes, want) {
		t.Fatalf("routes %q, want %q", routes, want)
	}
}

func TestUpRunsOnlyTheSelectedConnectionOfAFailoverGroup(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.RefuseConfigSet()

	part := stack.QueuePartName(adHocGroup) + ":database"
	live := startRun(t, "-C", failoverQueueApp(t, srv.Port(), 1), jsonArg, upName, "--"+onlyFlag, part)

	live.untilStatus(func(e queueEvent) bool {
		if e.Name != part {
			t.Fatalf("event of part %q, want only %s", e.Name, part)
		}

		return *e.Workers == 1
	})

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	if strings.Contains(live.stderr.String(), "queue:work "+testRedisConfig) {
		t.Fatalf("stderr %q starts a redis worker, want only the database part", live.stderr)
	}
}
