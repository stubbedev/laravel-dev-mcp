package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/testfs"
)

const (
	devTestPart  = "serve"
	devTestQueue = "queue:default"
	devTestLine  = "listening"
	devTestRoot  = "/app"
)

var errDevTestProbe = errors.New("probe down")

func openDevSession(t *testing.T, dir string, parts ...rundir.Part) *rundir.Session {
	t.Helper()

	session, err := rundir.Open(t.Context(), dir, rundir.State{
		Root:      devTestRoot,
		PID:       os.Getpid(),
		Command:   "up",
		StartedAt: time.Now().UTC(),
		Parts:     parts,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		err := session.Close()
		if err != nil {
			t.Error(err)
		}
	})

	return session
}

func resultText(t *testing.T, result toolResult) string {
	t.Helper()

	if len(result.Content) != 1 {
		t.Fatalf("result has %d blocks, want 1", len(result.Content))
	}

	return result.Content[0].Text
}

func TestDevStatusWithNothingRunningSaysHowToStart(t *testing.T) {
	t.Parallel()

	result, err := devStatusOf(
		ctxWithFormat(t.Context(), formatJSON),
		filepath.Join(testfs.ShortTempDir(t), "app"),
		devTestRoot,
	)
	if err != nil {
		t.Fatal(err)
	}

	var got stoppedStack

	err = json.Unmarshal([]byte(resultText(t, result)), &got)
	if err != nil || got.Running || got.Start != `laraveld -C "/app" up` {
		t.Fatalf("dev_status = %s (%v), want running false and the start command", resultText(t, result), err)
	}
}

func TestDevStatusReportsEveryRunningPart(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(testfs.ShortTempDir(t), "app")
	serve := rundir.Starting(devTestPart)
	serve.Host, serve.Port = "127.0.0.1", 8000
	session := openDevSession(t, dir, serve)

	err := session.State().Update(devTestPart, func(part rundir.Part) rundir.Part { return part.Start(42) })
	if err != nil {
		t.Fatal(err)
	}

	result, err := devStatusOf(ctxWithFormat(t.Context(), formatJSON), dir, devTestRoot)
	if err != nil {
		t.Fatal(err)
	}

	var got rundir.Status

	err = json.Unmarshal([]byte(resultText(t, result)), &got)
	if err != nil || !got.Running || len(got.Parts()) != 1 {
		t.Fatalf("dev_status = %s (%v), want one running part", resultText(t, result), err)
	}

	if part := got.Parts()[0]; part.Name != devTestPart || part.State != rundir.PhaseRunning || part.PID != 42 ||
		part.Port != 8000 {
		t.Fatalf("part %+v, want %s running as pid 42 on 8000", part, devTestPart)
	}
}

func TestDevRestartWithNothingRunningIsAToolError(t *testing.T) {
	t.Parallel()

	result, err := devRestartOf(
		t.Context(),
		filepath.Join(testfs.ShortTempDir(t), "app"),
		devTestRoot,
		[]string{devTestPart},
	)
	if err != nil || !result.IsError || !strings.Contains(resultText(t, result), "laraveld") {
		t.Fatalf("dev_restart = %+v, %v; want a tool error naming the start command", result, err)
	}
}

func TestDevLogShowsEachPartPrefixedOrOneAlone(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(testfs.ShortTempDir(t), "app")
	session := openDevSession(t, dir, rundir.Starting(devTestPart), rundir.Starting(devTestQueue))

	for name, log := range session.Logs() {
		_, err := io.WriteString(log, name+" "+devTestLine+"\n")
		if err != nil {
			t.Fatal(err)
		}
	}

	result, err := devLog(dir, map[string]any{})
	if err != nil || resultText(t, result) != stack.Prefixed(devTestQueue, devTestQueue+" "+devTestLine)+"\n"+
		stack.Prefixed(devTestPart, devTestPart+" "+devTestLine) {
		t.Fatalf("logs source=dev = %q, %v", resultText(t, result), err)
	}

	result, err = devLog(dir, map[string]any{devLogNameKey: devTestPart})
	if err != nil || resultText(t, result) != devTestPart+" "+devTestLine {
		t.Fatalf("logs source=dev name=%s = %q, %v", devTestPart, resultText(t, result), err)
	}

	result, err = devLog(dir, map[string]any{devLogNameKey: "nope"})
	if err != nil || !result.IsError {
		t.Fatalf("logs source=dev name=nope = %+v, %v; want a tool error", result, err)
	}
}

func TestQueueWorkersCheck(t *testing.T) {
	t.Parallel()

	running := rundir.Status{Root: devTestRoot, Running: true, Commands: []rundir.State{{
		Root: devTestRoot, PID: 1, Command: "up", StartedAt: time.Time{},
		Parts: []rundir.Part{rundir.Starting(devTestQueue).Start(1)},
	}}}
	stopped := rundir.Status{Root: devTestRoot, Running: false, Commands: nil}
	unread := func(context.Context) (queueBacklog, error) {
		t.Error("the backlog was read while a worker group runs")

		return queueBacklog{connection: "", pending: 0, idle: ""}, nil
	}
	backlog := func(pending int64, err error) backlogReader {
		return func(context.Context) (queueBacklog, error) {
			return queueBacklog{connection: "redis", pending: pending, idle: ""}, err
		}
	}
	idle := func(context.Context) (queueBacklog, error) {
		return queueBacklog{connection: "sync", pending: 0, idle: "the sync driver runs each job as it is pushed"}, nil
	}

	cases := []struct {
		name   string
		status rundir.Status
		read   backlogReader
		want   string
	}{
		{name: "a group runs", status: running, read: unread, want: statusOK},
		{name: "jobs wait for no worker", status: stopped, read: backlog(3, nil), want: statusWarn},
		{name: "nothing waits", status: stopped, read: backlog(0, nil), want: statusOK},
		{name: "the driver needs no worker", status: stopped, read: idle, want: statusOK},
		{
			name:   "the queue is unreadable",
			status: stopped,
			read:   backlog(0, errDevTestProbe),
			want:   statusSkip,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := queueWorkersCheck(t.Context(), tc.status, tc.read); got.Status != tc.want {
				t.Fatalf("check %+v, want status %s", got, tc.want)
			}
		})
	}
}

func TestProbeBacklogSaysWhyADriverNeedsNoWorker(t *testing.T) {
	t.Parallel()

	proj := laraveltest.Project(t, laraveltest.Files{
		testConfigFile("queue"): `<?php return ['default' => 'later', ` +
			`'connections' => ['later' => ['driver' => 'deferred']]];`,
	})

	read, err := probeBacklog(proj, devconfig.Defaults().Queue)(t.Context())
	if err != nil || !strings.Contains(read.idle, `"later" uses the deferred driver`) {
		t.Fatalf("backlog %+v, %v; want why the deferred driver needs no worker", read, err)
	}
}

func TestProbeBacklogCannotReadADriverWithoutAProbe(t *testing.T) {
	t.Parallel()

	proj := laraveltest.Project(t, laraveltest.Files{
		testConfigFile("queue"): `<?php return ['default' => 'aws', 'connections' => ['aws' => ['driver' => 'sqs']]];`,
	})

	_, err := probeBacklog(proj, devconfig.Defaults().Queue)(t.Context())
	if !errors.Is(err, errNoBacklog) || !strings.Contains(err.Error(), "sqs") {
		t.Fatalf("backlog error %v, want errNoBacklog naming the sqs driver", err)
	}
}
