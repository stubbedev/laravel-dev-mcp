package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/procgroup"
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/testwait"
)

const (
	testGrace   = time.Second
	fakeLogVar  = "FAKE_LOG"
	caddyfileAt = "/app/Caddyfile"
	buildInfo   = "build-info"
	fakeSelf    = `#!/bin/sh
[ "$1" = __frankenphp ] || exit 64
shift
if [ "$1" = run ]; then
	printf '{"args":["run","-c","%s"],"env":["PATH=%s","%s=%s","FAKE_LOG=%s","CADDY_SERVER_LOGGER=json"],"dir":"%s"}' \
		"$3" "$PATH" "` + FrankenPHPCaptureEnv + `" "$` + FrankenPHPCaptureEnv + `" "$FAKE_LOG" "$PWD" \
		> "$` + FrankenPHPCaptureEnv + `"
	exit 0
fi
exec "$` + FrankenPHPBinaryEnv + `" "$@"
`
	fakeFrankenPHP = `#!/bin/sh
case "$1" in
run) echo "started $* $CADDY_SERVER_LOGGER $PATH" >> "$FAKE_LOG"; exec sleep 300 ;;
build-info) echo "build-info" >> "$FAKE_LOG" ;;
esac
`
	fakeManager = `frankenphp build-info && frankenphp run -c ` + caddyfileAt +
		` && sleep 0.2 && echo stopped >> "$FAKE_LOG"`
)

func TestShimCapturesARun(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	capture := filepath.Join(dir, captureFile)
	args := []string{frankenPHPRun, "-c", caddyfileAt}
	environ := []string{FrankenPHPCaptureEnv + "=" + capture}

	err := Shim{
		Args:    args,
		Getenv:  func(key string) string { return map[string]string{FrankenPHPCaptureEnv: capture}[key] },
		Environ: environ,
		Dir:     dir,
		Exec:    func(string, []string, []string) error { panic("a run is not executed") },
	}.Run()
	if err != nil {
		t.Fatal(err)
	}

	run, captured, err := readRun(capture)
	if err != nil || !captured || !slices.Equal(run.Args, args) || !slices.Equal(run.Env, environ) || run.Dir != dir {
		t.Fatalf("captured %+v (%v, %v), want the args, environment and directory", run, captured, err)
	}
}

func TestShimRunsTheRealFrankenPHPForAnythingElse(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		args []string
		env  map[string]string
		exec []string
		err  error
	}{
		{
			name: "build-info", args: []string{buildInfo}, env: map[string]string{FrankenPHPBinaryEnv: frankenPHPAt},
			exec: []string{frankenPHPAt, buildInfo}, err: nil,
		},
		{name: "no real frankenphp", args: []string{buildInfo}, env: map[string]string{}, exec: nil, err: errShimUnset},
		{name: "a run without a capture file", args: []string{frankenPHPRun}, env: nil, exec: nil, err: errShimUnset},
	}

	for _, test := range cases {
		var executed []string

		environ := []string{"A=1"}

		err := Shim{
			Args:    test.args,
			Getenv:  func(key string) string { return test.env[key] },
			Environ: environ,
			Dir:     t.TempDir(),
			Exec: func(argv0 string, argv, envv []string) error {
				if argv0 != argv[0] || !slices.Equal(envv, environ) {
					t.Errorf("%s: exec %s %q with %q, want argv[0] and the shim's environment", test.name, argv0, argv,
						envv)
				}

				executed = argv

				return nil
			},
		}.Run()
		if !errors.Is(err, test.err) || !slices.Equal(executed, test.exec) {
			t.Errorf("%s: err = %v, executed %q; want %v, %q", test.name, err, executed, test.err, test.exec)
		}
	}
}

type frankenPHPApp struct {
	dir     string
	bin     string
	log     string
	scratch string
	self    string
}

func newFrankenPHPApp(t *testing.T) frankenPHPApp {
	t.Helper()

	app := frankenPHPApp{
		dir: t.TempDir(), bin: t.TempDir(), log: "", scratch: t.TempDir(), self: "",
	}
	app.log = filepath.Join(app.bin, "log")
	app.self = filepath.Join(app.bin, "laraveld")
	writeScript(t, app.self, fakeSelf)
	writeScript(t, filepath.Join(app.bin, frankenPHPBin), fakeFrankenPHP)

	return app
}

func writeScript(t *testing.T, path, script string) {
	t.Helper()

	testfs.Write(t, path, script)

	err := os.Chmod(path, shimMode) //nolint:gosec // G302: a fake command must be executable
	if err != nil {
		t.Fatal(err)
	}
}

func (a frankenPHPApp) path() string {
	return a.bin + string(os.PathListSeparator) + os.Getenv(pathVar)
}

func (a frankenPHPApp) run(ctx context.Context, manager string, stderr *bytes.Buffer) (*procgroup.Group, error) {
	return OctaneFrankenPHP{Start: procgroup.Start, Executable: a.self, Scratch: a.scratch, Grace: testGrace}.Run(
		ctx, procgroup.Spec{
			Argv:   []string{"sh", "-c", manager},
			Dir:    a.dir,
			Env:    []string{pathVar + "=" + a.path(), fakeLogVar + "=" + a.log},
			Stdout: stderr,
			Stderr: stderr,
		})
}

func (a frankenPHPApp) logLines(t *testing.T) []string {
	t.Helper()

	raw, err := os.ReadFile(a.log)
	if err != nil {
		t.Fatalf("read the fake log: %v", err)
	}

	return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
}

func TestOctaneFrankenPHPRunsTheRunOctaneAsksFor(t *testing.T) {
	t.Parallel()

	app := newFrankenPHPApp(t)
	stderr := new(bytes.Buffer)

	group, err := app.run(t.Context(), fakeManager, stderr)
	if err != nil {
		t.Fatalf("Run: %v; stderr: %s", err, stderr)
	}

	t.Cleanup(func() { _ = group.Stop(context.WithoutCancel(t.Context()), 0) })

	testwait.Untilf(t, func() bool { return len(app.logLines(t)) == 3 }, "frankenphp runs")

	want := []string{
		"build-info",
		"stopped",
		"started run -c " + caddyfileAt + " " + caddyConsoleLogger + " " + app.path(),
	}
	if got := app.logLines(t); !slices.Equal(got, want) {
		t.Fatalf("log %q, want %q: the manager gone before the run, with console logs and no shim on PATH",
			got, want)
	}

	entries, err := os.ReadDir(app.scratch)
	if err != nil || len(entries) != 0 {
		t.Fatalf("scratch directory holds %v (%v), want it emptied", entries, err)
	}

	if stderr.Len() != 0 {
		t.Fatalf("stderr %q, want the start command's output dropped", stderr)
	}
}

func TestOctaneFrankenPHPWithoutARunReturnsTheExitedStartCommand(t *testing.T) {
	t.Parallel()

	app := newFrankenPHPApp(t)
	stderr := new(bytes.Buffer)

	group, err := app.run(t.Context(), "echo 'Class not found'; exit 3", stderr)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	testwait.Closed(t, group.Done())

	if code := group.ExitCode(); code != 3 {
		t.Fatalf("exit code %d, want the start command's 3", code)
	}

	for _, want := range []string{"Class not found\n", errNoFrankenPHPRun.Error(), "exit code 3"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr %q does not contain %q", stderr, want)
		}
	}
}

func TestOctaneFrankenPHPStopsTheStartCommandWhenCancelled(t *testing.T) {
	t.Parallel()

	app := newFrankenPHPApp(t)
	pidFile := filepath.Join(app.bin, "pid")
	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan error, 1)

	go func() {
		_, err := app.run(ctx, "echo $$ > "+pidFile+"; exec sleep 300", new(bytes.Buffer))
		finished <- err
	}()

	testwait.Untilf(t, func() bool {
		raw, err := os.ReadFile(pidFile) //nolint:gosec // G304: the test's own file

		return err == nil && strings.HasSuffix(string(raw), "\n")
	}, "the start command runs")
	cancel()

	err, _ := testwait.Receive(t, finished)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want %v", err, context.Canceled)
	}

	raw, err := os.ReadFile(pidFile) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}

	var pid int

	err = json.Unmarshal(bytes.TrimSpace(raw), &pid)
	if err != nil {
		t.Fatal(err)
	}

	testwait.Gone(t, pid)
}

func TestOctaneFrankenPHPNeedsFrankenPHP(t *testing.T) {
	t.Parallel()

	app := newFrankenPHPApp(t)

	_, err := OctaneFrankenPHP{
		Start:      procgroup.Start,
		Executable: app.self,
		Scratch:    app.scratch,
		Grace:      testGrace,
	}.Run(
		t.Context(),
		procgroup.Spec{
			Argv: []string{"sh", "-c", fakeManager}, Dir: app.dir, Env: []string{pathVar + "=" + app.scratch},
			Stdout: nil, Stderr: nil,
		},
	)
	if !errors.Is(err, errNoFrankenPHP) {
		t.Fatalf("Run = %v, want %v", err, errNoFrankenPHP)
	}
}
