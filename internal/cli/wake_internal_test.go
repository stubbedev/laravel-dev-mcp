package cli

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/resp/resptest"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/testfs"
)

const testRedisDB = 2

func TestQueueWakesOnTheConfiguredRedisDatabase(t *testing.T) {
	t.Parallel()

	srv := resptest.Start(t)
	root := queueAppPolling(t, srv.Port(), testLongPoll)
	testfs.Write(
		t,
		filepath.Join(root, "config", "database.php"),
		`<?php return ['redis' => ['default' => ['host' => '`+
			serve.DefaultHost+`', 'port' => '`+srv.Port()+`', 'database' => env('REDIS_DB')]]];`,
	)
	testfs.Write(t, filepath.Join(root, laravel.DotEnv), "REDIS_DB="+strconv.Itoa(testRedisDB)+"\n")

	live := startRun(t, "-C", root, jsonArg, queueName, adHocGroup, "--"+noWatchFlag, testGrace)

	live.untilStatus(func(e queueEvent) bool { return *e.Workers == 0 })

	pushed := time.Now()

	srv.DB(testRedisDB).RPush(testRedisList, "{}")

	up := live.untilStatus(func(e queueEvent) bool { return *e.Workers == 1 })
	if elapsed := time.Since(pushed); up[queue.EventWorkerStarted] != 1 || elapsed >= testLongPoll {
		t.Fatalf("events up to 1 worker: %v after %v; want one worker started by the db %d keyspace event, "+
			"before the %v poll", up, elapsed, testRedisDB, testLongPoll)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}
