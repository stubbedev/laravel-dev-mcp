package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/clock/clocktest"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/testwait"
	"github.com/stubbedev/laraveld/internal/watch"
)

const testGrace = "--" + graceFlag + "=1s"

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p) //nolint:wrapcheck // an io.Writer passes its buffer's result through unchanged
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

type liveRun struct {
	t      *testing.T
	cancel context.CancelFunc
	exit   chan int
	lines  *bufio.Reader
	stderr *lockedBuffer
}

func startRun(t *testing.T, args ...string) *liveRun {
	t.Helper()

	return startRunWith(t, map[string]string{pathVar: os.Getenv(pathVar)}, args...)
}

func startRunWith(t *testing.T, environ map[string]string, args ...string) *liveRun {
	t.Helper()

	return startLive(t, environ, func(ctx context.Context, process host) int { return run(ctx, args, process) })
}

func startRunOn(t *testing.T, clk clock.Clock, environ map[string]string, args ...string) *liveRun {
	t.Helper()

	return startLive(t, environ, func(ctx context.Context, process host) int {
		process.clock = clk

		return run(ctx, args, process)
	})
}

func startLive(t *testing.T, environ map[string]string, main func(context.Context, host) int) *liveRun {
	t.Helper()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}

	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})

	err = reader.SetReadDeadline(time.Now().Add(testwait.Timeout))
	if err != nil {
		t.Fatalf("set read deadline: %v", err)
	}

	stderr := new(lockedBuffer)
	process := testHost(t, false, environ, new(fakeServer).serve)
	process.stdout = writer
	process.stderr = stderr

	ctx, cancel := context.WithCancel(t.Context())
	live := &liveRun{t: t, cancel: cancel, exit: make(chan int, 1), lines: bufio.NewReader(reader), stderr: stderr}

	go func() {
		live.exit <- main(ctx, process)
	}()

	t.Cleanup(func() {
		cancel()
		live.wait()
	})

	return live
}

func (r *liveRun) line() string {
	r.t.Helper()

	line, err := r.lines.ReadString('\n')
	if err != nil {
		r.t.Fatalf("read stdout line: %v; stderr: %s", err, r.stderr)
	}

	return strings.TrimSuffix(line, "\n")
}

func (r *liveRun) wait() int {
	r.t.Helper()

	exit, _ := testwait.Receive(r.t, r.exit)
	r.exit <- exit

	return exit
}

func (r *liveRun) stop() int {
	r.t.Helper()

	r.cancel()

	return r.wait()
}

func TestRunCancelStopsTheWholeGroupAndExitsZero(t *testing.T) {
	t.Parallel()

	root := watchedApp(t)
	live := startRun(t, "-C", root, "run", testGrace, "--",
		"sh", "-c", `sleep 300 & echo "$$ $! $(pwd -P) $LARAVELD"; wait`)

	fields := strings.Fields(live.line())
	if len(fields) != 4 {
		t.Fatalf("child printed %q, want leader pid, grandchild pid, working directory and marker", fields)
	}

	wantDir, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("resolve %s: %v", root, err)
	}

	_, marker, _ := strings.Cut(childMarker, "=")
	if fields[2] != wantDir || fields[3] != marker {
		t.Fatalf("child ran in %s with marker %q, want %s and %q", fields[2], fields[3], wantDir, marker)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	for _, pid := range pids(t, fields[:2]) {
		testwait.Gone(t, pid)
	}

	if !strings.Contains(live.stderr.String(), statusPrefix+"sh: "+string(supervise.Stopped)) {
		t.Fatalf("stderr %q has no stopped status line", live.stderr)
	}
}

func TestRunJSONEmitsOneObjectPerEventLine(t *testing.T) {
	t.Parallel()

	root := watchedApp(t)
	live := startRun(t, "-C", root, jsonArg, "run", testGrace, "--name", "worker", "--",
		"sh", "-c", "echo child output; exec sleep 300")

	decode := func(line string) map[string]any {
		var event map[string]any

		err := json.Unmarshal([]byte(line), &event)
		if err != nil {
			t.Fatalf("stdout line %q is not one JSON object: %v", line, err)
		}

		return event
	}

	if event := decode(live.line()); event["event"] != string(supervise.Started) || event["name"] != "worker" {
		t.Fatalf("first event %v, want started of worker", event)
	}

	testfs.Write(t, filepath.Join(root, changedPath), "<?php\n")

	restarted := decode(live.line())
	if restarted["event"] != string(supervise.Restarted) || restarted["reason"] != string(supervise.ReasonChange) {
		t.Fatalf("event after a change %v, want a restart for the change", restarted)
	}

	testwait.Untilf(t, func() bool { return strings.Count(live.stderr.String(), "child output\n") == 2 },
		"stderr has the stdout of both children")

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	if event := decode(live.line()); event["event"] != string(supervise.Stopped) {
		t.Fatalf("last event %v, want stopped", event)
	}
}

func TestRunUsageErrors(t *testing.T) {
	t.Parallel()

	root := watchedApp(t)

	for _, args := range [][]string{
		{"run"},
		{runName, "--"},
		{runName, "sh", "-c", trueCommand},
		{runName, "sh", "--", "-c", trueCommand},
		{runName, "--" + noWatchFlag, "--" + watchFlag, appDir, "--", trueCommand},
		{runName, "--" + graceFlag + "=-1s", "--", trueCommand},
	} {
		got := runFake(t, append([]string{"-C", root}, args...)...)
		if got.exit != exitUsage {
			t.Errorf("%v: exit = %d, want %d; stderr = %s", args, got.exit, exitUsage, got.stderr)
		}
	}
}

func TestRunWatchSet(t *testing.T) {
	t.Parallel()

	defaults := watch.LaravelDefaults.Include
	staging := laravel.SpecificEnvFile(stagingEnv)
	cases := []struct {
		flags   runFlags
		envFile string
		want    []string
	}{
		{flags: runFlags{watch: nil, noWatch: false, name: "", grace: 0}, envFile: laravel.DotEnv, want: defaults},
		{
			flags:   runFlags{watch: nil, noWatch: false, name: "", grace: 0},
			envFile: staging,
			want:    append(slices.Clone(defaults), staging),
		},
		{
			flags:   runFlags{watch: []string{appDir}, noWatch: false, name: "", grace: 0},
			envFile: staging,
			want:    []string{appDir},
		},
		{flags: runFlags{watch: nil, noWatch: true, name: "", grace: 0}, envFile: staging, want: nil},
	}

	for _, tc := range cases {
		if got := tc.flags.include(tc.envFile); !slices.Equal(got, tc.want) || (got == nil) != (tc.want == nil) {
			t.Errorf("%+v with %s selected watches %q, want %q", tc.flags, tc.envFile, got, tc.want)
		}
	}

	if !slices.Equal(watch.LaravelDefaults.Include, defaults) ||
		slices.Contains(defaults, staging) {
		t.Fatalf("the default watch set was modified: %q", watch.LaravelDefaults.Include)
	}
}

func TestRunWithoutWatchingGivesUpAndExitsOne(t *testing.T) {
	t.Parallel()

	fake := clocktest.New(time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC))
	live := startRunOn(t, fake, map[string]string{pathVar: os.Getenv(pathVar)}, "-C", watchedApp(t), runName,
		"--"+noWatchFlag, "--", "sh", "-c", "echo crashing >&2; exit 3")

	for crash := 1; crash < supervise.MaxCrashes; crash++ {
		fake.Next(t, clock.Backoff(crash)).Fire()
	}

	if exit := live.wait(); exit != exitFailure {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitFailure, live.stderr)
	}

	fake.NoNext(t)

	stderr := live.stderr.String()
	if !strings.Contains(stderr, statusPrefix+"sh: "+string(supervise.GaveUp)) ||
		!strings.Contains(stderr, supervise.ErrGaveUp.Error()) || !strings.Contains(stderr, "crashing") {
		t.Fatalf("stderr %q, want the gave_up status line, the give-up error and the child's stderr", stderr)
	}
}
