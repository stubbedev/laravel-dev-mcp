package cli

import (
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/testfs"
)

const (
	horizonLockJSON = `{"packages": [{"name": "` + laravel.HorizonPackage + `", "version": "v5.30.0"}], ` +
		`"packages-dev": []}`
	twoConnectionHorizon = `<?php return ['defaults' => [
		'a' => ['connection' => 'redis', 'maxProcesses' => 1],
		'b' => ['connection' => 'redis-long', 'maxProcesses' => 1],
	]];`
)

func withUnmappableHorizon(t *testing.T, app fakeApp) fakeApp {
	t.Helper()

	testfs.WriteTree(t, app.root, map[string]string{
		queue.HorizonConfigFile(): twoConnectionHorizon,
		"config/queue.php": `<?php return ['default' => 'redis', 'connections' => [` +
			`'redis' => ['driver' => 'redis'], 'redis-long' => ['driver' => 'redis']]];`,
	})

	return app
}

func assertHorizonError(t *testing.T, what string, got runResult) {
	t.Helper()

	if got.exit == exitOK {
		t.Fatalf("%s: exit = %d, want a failure", what, got.exit)
	}

	for _, want := range []string{queue.HorizonConfigFile(), "redis, redis-long", devconfig.FileName} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("%s: stderr %q does not name %s", what, got.stderr, want)
		}
	}
}

func TestServeRunsWhenHorizonCannotBeMapped(t *testing.T) {
	t.Parallel()

	app := withUnmappableHorizon(t, newFakePHPApp(t, horizonLockJSON))
	live, _ := app.start(t)

	app.awaitLog(t, fakeStarted, 1)

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

func TestQueueFailsWithTheHorizonError(t *testing.T) {
	t.Parallel()

	app := withUnmappableHorizon(t, newFakePHPApp(t, horizonLockJSON))

	assertHorizonError(t, queueName, app.run(t, queueName))
	assertHorizonError(t, queueName+" ad hoc", app.run(t, queueName, "--"+maxFlag, "2"))
}

func TestUpFailsWithTheHorizonErrorOnlyWithTheQueue(t *testing.T) {
	t.Parallel()

	app := withUnmappableHorizon(t, stackApp(t, horizonLockJSON))

	assertHorizonError(t, upName, app.run(t, upName))

	live := app.up(t, jsonArg, "--"+exceptFlag, queueName)
	awaitEvents(t, live, supervise.Started, serveName, partA, partB)

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

func TestConfigShowsTheHorizonErrorUnderQueue(t *testing.T) {
	t.Parallel()

	app := withUnmappableHorizon(t, newFakePHPApp(t, horizonLockJSON))
	effective := configOf(t, app.root)

	if !strings.Contains(effective.Queue.Error, queue.HorizonConfigFile()) || effective.Queue.DetectedFrom != "" ||
		len(effective.Queue.Groups) != 0 || effective.Serve.Error != "" {
		t.Errorf("queue = %+v, serve error %q; want the queue to name %s and serve to have no error",
			effective.Queue, effective.Serve.Error, queue.HorizonConfigFile())
	}
}
