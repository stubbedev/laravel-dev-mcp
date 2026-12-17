package cli

import (
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/queue/scaling"
	"github.com/stubbedev/laraveld/internal/resp/resptest"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/testnet"
)

const busyArg = "--" + busyFlag

func busyCounts(workers int, backlog *rundir.QueueBacklog) rundir.QueueCounts {
	return rundir.QueueCounts{
		QueueBacklog: backlog, Connection: testRedisConfig, Scaling: scaling.Auto, Workers: workers, Draining: 0,
		ProbeError: "",
	}
}

func TestStatusBusyVerdictOfAQueuePart(t *testing.T) {
	t.Parallel()

	part := rundir.Starting(stack.QueuePartName(adHocGroup))
	failed := busyCounts(0, &rundir.QueueBacklog{Pending: 0, Reserved: 0, Delayed: 0})
	failed.ProbeError = "connection refused"
	fixed := busyCounts(0, nil)
	fixed.Scaling = scaling.Fixed

	cases := []struct {
		name string
		part rundir.Part
		busy bool
	}{
		{name: "no reading yet", part: part, busy: true},
		{name: "a worker runs", part: part.Measure(busyCounts(1, nil)), busy: true},
		{
			name: "pending",
			part: part.Measure(busyCounts(0, &rundir.QueueBacklog{Pending: 1, Reserved: 0, Delayed: 0})),
			busy: true,
		},
		{
			name: "reserved",
			part: part.Measure(busyCounts(0, &rundir.QueueBacklog{Pending: 0, Reserved: 1, Delayed: 0})),
			busy: true,
		},
		{
			name: "delayed",
			part: part.Measure(busyCounts(0, &rundir.QueueBacklog{Pending: 0, Reserved: 0, Delayed: 1})),
			busy: true,
		},
		{name: "probe failed", part: part.Measure(failed), busy: true},
		{name: "fixed without workers", part: part.Measure(fixed), busy: true},
		{
			name: "all zero",
			part: part.Measure(busyCounts(0, &rundir.QueueBacklog{Pending: 0, Reserved: 0, Delayed: 0})),
			busy: false,
		},
		{name: "stopped", part: part.Measure(busyCounts(1, nil)).Stop(), busy: false},
	}

	for _, test := range cases {
		if got := verdictOf(test.part); got.Busy != test.busy || got.Reason == "" {
			t.Errorf("%s: verdict %+v, want busy %v with a reason", test.name, got, test.busy)
		}
	}

	if got := verdictOf(part.Measure(failed)); !got.failed || !strings.Contains(got.Reason, failed.ProbeError) {
		t.Errorf("verdict of a failed probe %+v, want it failed with the probe error", got)
	}
}

func TestStatusBusyIgnoresPartsThatAreNoQueueGroup(t *testing.T) {
	t.Parallel()

	report := busyOf([]rundir.Part{rundir.Starting(serveName).Start(1)})
	if report.Busy || len(report.Parts) != 0 {
		t.Fatalf("busy report %+v of a server alone, want not busy and no parts", report)
	}
}

func busyQueueApp(t *testing.T, redisPort string) (fakeApp, *liveRun) {
	t.Helper()

	app := fakeApp{
		root: queueApp(t, redisPort), log: "",
		environ: map[string]string{pathVar: os.Getenv(pathVar), rundir.StateHomeEnv: t.TempDir()},
	}

	return app, startRunWith(t, app.environ, "-C", app.root, jsonArg, queueName, adHocGroup, "--"+noWatchFlag,
		testGrace)
}

func requireBusyExit(t *testing.T, app fakeApp, want int) runResult {
	t.Helper()

	got := app.run(t, statusName, busyArg)
	if got.exit != want || got.stdout != "" {
		t.Fatalf("status --busy exit = %d, stdout %q, stderr %q; want %d and no output", got.exit, got.stdout,
			got.stderr, want)
	}

	return got
}

func TestStatusBusyWhileAQueueWorkerRuns(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.RPush(testRedisList, slices.Repeat([]string{"{}"}, testJobs)...)

	app, live := busyQueueApp(t, srv.Port())
	live.untilStatus(func(e queueEvent) bool { return *e.Workers == testMaxWorkers })

	if got := requireBusyExit(t, app, exitOK); got.stderr != "" {
		t.Fatalf("status --busy stderr %q, want none", got.stderr)
	}
}

func TestStatusBusyWhileOnlyADelayedJobWaits(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	srv.ZAdd(testRedisDelay, float64(time.Now().Add(time.Hour).Unix()), "{}")

	app, live := busyQueueApp(t, srv.Port())
	live.untilStatus(func(e queueEvent) bool { return e.Delayed == 1 && *e.Workers == 0 })

	requireBusyExit(t, app, exitOK)
}

func TestStatusNotBusyWithNoWorkerAndNoJob(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)

	app, live := busyQueueApp(t, srv.Port())
	live.untilStatus(func(e queueEvent) bool { return *e.Workers == 0 && *e.Pending == 0 })

	if got := requireBusyExit(t, app, exitFailure); got.stderr != "" {
		t.Fatalf("status --busy stderr %q, want none", got.stderr)
	}

	got := app.run(t, jsonArg, statusName, busyArg)

	var report busyReport

	err := json.Unmarshal([]byte(got.stdout), &report)
	if got.exit != exitFailure || err != nil || report.Busy || len(report.Parts) != 1 ||
		report.Parts[0].Name != stack.QueuePartName(adHocGroup) || report.Parts[0].Busy {
		t.Fatalf("status --json --busy exit = %d, stdout %q (%v); want %d and one idle part", got.exit, got.stdout,
			err, exitFailure)
	}

	if !strings.Contains(got.stderr, `"`+codeNotBusy+`"`) {
		t.Fatalf("status --json --busy stderr %q, want the %s code", got.stderr, codeNotBusy)
	}
}

func TestStatusBusyWhenTheProbeFails(t *testing.T) {
	t.Parallel()

	app, live := busyQueueApp(t, strconv.Itoa(testnet.FreePort(t)))
	live.untilStatus(func(queueEvent) bool { return true })

	if got := requireBusyExit(t, app, exitOK); !strings.Contains(got.stderr, probeFailedFor) {
		t.Fatalf("status --busy stderr %q, want why the probe failed", got.stderr)
	}
}

func TestStatusBusyWithNothingRunningIsNotFound(t *testing.T) {
	t.Parallel()

	app := fakeApp{
		root: queueApp(t, "1"), log: "",
		environ: map[string]string{pathVar: os.Getenv(pathVar), rundir.StateHomeEnv: t.TempDir()},
	}

	if got := app.run(t, statusName, busyArg); got.exit != exitNotFound {
		t.Fatalf("status --busy exit = %d, stderr %q; want %d", got.exit, got.stderr, exitNotFound)
	}

	if got := app.run(t, statusName, busyArg, "--"+waitFlag); got.exit != exitUsage {
		t.Fatalf("status --busy --wait exit = %d, stderr %q; want %d", got.exit, got.stderr, exitUsage)
	}
}
