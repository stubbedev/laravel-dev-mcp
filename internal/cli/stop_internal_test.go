package cli

import (
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/resp/resptest"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/testnet"
	"github.com/stubbedev/laraveld/internal/testwait"
)

func TestStopEndsEveryStandaloneCommandOfTheApp(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	app := newFakePHPApp(t, plainLockJSON)
	app.root = queueAppPolling(t, srv.Port(), testLongPoll)
	testfs.Write(t, filepath.Join(app.root, laravel.ComposerLockFile), plainLockJSON)

	serving, _ := startBinary(t, app.environ, "-C", app.root, jsonArg, serveName,
		"--"+portFlag, strconv.Itoa(testnet.FreePort(t)), "--"+noWatchFlag)
	server := requireStarted(t, serving, serveName)

	queueing, _ := startBinary(t, app.environ, "-C", app.root, jsonArg, queueName, adHocGroup,
		"--"+noWatchFlag, testGrace)
	queueing.untilStatus(func(e queueEvent) bool { return *e.Workers == 0 })

	names := make([]string, 0, 2)
	for _, part := range app.status(t) {
		names = append(names, part.Name)
	}

	slices.Sort(names)

	if want := []string{stack.QueuePartName(adHocGroup), serveName}; !slices.Equal(names, want) {
		t.Fatalf("status lists %q, want the parts of both commands %q", names, want)
	}

	if got := app.run(t, stopName); got.exit != exitOK {
		t.Fatalf("stop exit = %d, want %d; stderr: %s", got.exit, exitOK, got.stderr)
	}

	for name, live := range map[string]*liveRun{serveName: serving, queueName: queueing} {
		if exit := live.wait(); exit != exitOK {
			t.Fatalf("%s exit = %d, want %d; stderr: %s", name, exit, exitOK, live.stderr)
		}
	}

	testwait.Gone(t, -server.PID)

	if got := app.run(t, statusName); got.exit != exitNotFound {
		t.Fatalf("status exit = %d after stop, want %d; stdout: %s", got.exit, exitNotFound, got.stdout)
	}

	logs, err := rundir.LogNames(app.runtimeDir(t))
	if want := []string{stack.QueuePartName(adHocGroup), serveName}; err != nil || !slices.Equal(logs, want) {
		t.Fatalf("logs after a clean stop: %q, %v; want both parts' logs kept %q", logs, err, want)
	}
}
