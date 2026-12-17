package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/clock/clocktest"
	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/testnet"
	"github.com/stubbedev/laraveld/internal/testwait"
)

const (
	fakeLogEnv         = "FAKE_PHP_LOG"
	fakeReloadEnv      = "FAKE_RELOAD_EXIT"
	fakeReloadPIDEnv   = "FAKE_RELOAD_PID"
	fakeStarted        = "start"
	fakeReloaded       = "reload"
	changedPath        = "app/Changed.php"
	octaneLockJSON     = `{"packages": [{"name": "laravel/octane", "version": "v2.6.0"}], "packages-dev": []}`
	octaneConfig       = "<?php\n\nreturn ['server' => env('OCTANE_SERVER', 'roadrunner')];\n"
	fakeManagerStopped = "manager stopped"
	fakeFrankenPHPRun  = "frankenphp run"
	fakePHP            = `#!/bin/sh
if [ "$2 $3" = "octane:start --server=frankenphp" ]; then
	echo "` + fakeStarted + ` $*" >> "$` + fakeLogEnv + `"
	frankenphp run -c Caddyfile && echo "` + fakeManagerStopped + `" >> "$` + fakeLogEnv + `"
	exit
fi
case "$2" in
octane:start | serve | reverb:start) echo "` + fakeStarted + ` $*" >> "$` + fakeLogEnv + `"; exec sleep 300 ;;
octane:reload) echo "` + fakeReloaded + ` $*" >> "$` + fakeLogEnv + `"; exit "${` + fakeReloadEnv + `:-0}" ;;
esac
exit 64
`
	fakeFrankenPHP = `#!/bin/sh
[ "$1" = run ] || exit 64
echo "` + fakeFrankenPHPRun + ` $* $CADDY_SERVER_LOGGER" >> "$` + fakeLogEnv + `"
exec sleep 300
`
)

type fakeApp struct {
	root    string
	log     string
	environ map[string]string
}

func newFakeApp(t *testing.T, octaneServer string) fakeApp {
	t.Helper()

	app := newFakePHPApp(t, octaneLockJSON)
	testfs.Mkdir(t, filepath.Join(app.root, "config"))
	app.touch(t, filepath.Join("config", "octane.php"), octaneConfig)
	app.touch(t, laravel.DotEnv, "OCTANE_SERVER="+octaneServer+"\n")

	return app
}

func newFakePHPApp(t *testing.T, composerLock string) fakeApp {
	t.Helper()

	root := watchedApp(t)
	testfs.Write(t, filepath.Join(root, laravel.ComposerLockFile), composerLock)

	bin := t.TempDir()
	php := writeExecutable(t, filepath.Join(bin, "php"), fakePHP)

	log := filepath.Join(bin, "php.log")

	return fakeApp{
		root: root,
		log:  log,
		environ: map[string]string{
			pathVar:             os.Getenv(pathVar),
			devconfig.PHPEnv:    php,
			fakeLogEnv:          log,
			rundir.StateHomeEnv: t.TempDir(),
		},
	}
}

func writeExecutable(t *testing.T, path, script string) string {
	t.Helper()

	err := os.WriteFile(path, []byte(script), 0o700) //nolint:gosec // G306: a fake command must be executable
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func (a fakeApp) start(t *testing.T, args ...string) (*liveRun, int) {
	t.Helper()

	port := testnet.FreePort(t)
	live := startRunWith(t, a.environ,
		slices.Concat([]string{"-C", a.root, jsonArg, serveName, "--" + portFlag, strconv.Itoa(port)}, args)...)

	return live, port
}

func (a fakeApp) logLines(t *testing.T) []string {
	t.Helper()

	raw, err := os.ReadFile(a.log)
	if err != nil {
		t.Fatalf("read the fake php log: %v", err)
	}

	return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
}

func (a fakeApp) count(t *testing.T, prefix string) int {
	t.Helper()

	return len(slices.DeleteFunc(a.logLines(t), func(line string) bool { return !strings.HasPrefix(line, prefix) }))
}

func (a fakeApp) awaitLog(t *testing.T, prefix string, want int) {
	t.Helper()

	testwait.Untilf(t, func() bool {
		_, err := os.Stat(a.log)

		return err == nil && a.count(t, prefix) >= want
	}, "the fake php logs %d %q lines", want, prefix)
}

func (a fakeApp) touch(t *testing.T, rel, content string) {
	t.Helper()

	testfs.Write(t, filepath.Join(a.root, rel), content)
}

type eventLine struct {
	At          time.Time        `json:"at"`
	Event       supervise.Kind   `json:"event"`
	Name        string           `json:"name"`
	PID         int              `json:"pid"`
	Paths       []string         `json:"paths"`
	Why         supervise.Reason `json:"reason"`
	ReloadError string           `json:"reload_error"`
}

func nextEvent(t *testing.T, live *liveRun) eventLine {
	t.Helper()

	line := live.line()

	var event eventLine

	err := json.Unmarshal([]byte(line), &event)
	if err != nil {
		t.Fatalf("stdout line %q is not an event: %v", line, err)
	}

	return event
}

func requireRestartFor(t *testing.T, live *liveRun, path string) eventLine {
	t.Helper()

	event := nextEvent(t, live)
	if event.Event != supervise.Restarted || event.Why != supervise.ReasonChange ||
		!slices.Equal(event.Paths, []string{path}) {
		t.Fatalf("event %+v, want a restart for %s; stderr: %s", event, path, live.stderr)
	}

	return event
}

func requireReloadFor(t *testing.T, live *liveRun, kind supervise.Kind, path string) {
	t.Helper()

	event := nextEvent(t, live)
	if event.Event != kind || event.Name != serveName || event.Why != supervise.ReasonChange ||
		!slices.Equal(event.Paths, []string{path}) || (event.ReloadError != "") != (kind == supervise.ReloadFailed) {
		t.Fatalf("event %+v, want %s for %s; stderr: %s", event, kind, path, live.stderr)
	}
}

func (a fakeApp) status(t *testing.T) []rundir.Part {
	t.Helper()

	got := a.run(t, jsonArg, statusName)
	if got.exit != exitOK {
		t.Fatalf("status exit = %d, want %d; stderr: %s", got.exit, exitOK, got.stderr)
	}

	var status rundir.Status

	err := json.Unmarshal([]byte(got.stdout), &status)
	if err != nil {
		t.Fatalf("decode the status %q: %v", got.stdout, err)
	}

	return status.Parts()
}

func requireStarted(t *testing.T, live *liveRun, name string) eventLine {
	t.Helper()

	event := nextEvent(t, live)
	if event.Event != supervise.Started || event.Name != name {
		t.Fatalf("first event %+v, want %s started; stderr: %s", event, name, live.stderr)
	}

	return event
}

func TestServeSwooleReloadsCodeAndRestartsOnEnv(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")
	live, port := app.start(t)
	requireStarted(t, live, serveName)

	address := serve.DefaultHost + ":" + strconv.Itoa(port)
	serving := statusPrefix + "serving with octane (swoole) on http://" + address +
		", 2 workers, reload on change (laravel/octane in composer.lock, OCTANE_SERVER=swoole)\n"

	if !strings.HasPrefix(live.stderr.String(), serving) {
		t.Fatalf("stderr %q does not start with the status line %q", live.stderr, serving)
	}

	app.awaitLog(t, fakeStarted, 1)

	wantStart := fakeStarted + " artisan octane:start --server=swoole --host=" + serve.DefaultHost +
		" --port=" + strconv.Itoa(port) + " --workers=2"
	if got := app.logLines(t)[0]; got != wantStart {
		t.Fatalf("the server ran %q, want %q", got, wantStart)
	}

	app.touch(t, changedPath, "<?php\n")
	requireReloadFor(t, live, supervise.Reloaded, changedPath)

	status := app.status(t)
	if len(status) != 1 || status[0].Reloads != 1 || status[0].Restarts != 0 ||
		status[0].LastReloadReason != changedPath || status[0].LastReloadError != "" {
		t.Fatalf("status parts %+v, want serve with one reload for %s and no restart", status, changedPath)
	}

	app.touch(t, laravel.DotEnv, "OCTANE_SERVER=swoole\nAPP_DEBUG=true\n")
	requireRestartFor(t, live, laravel.DotEnv)

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	if got := app.count(t, fakeReloaded); got != 1 {
		t.Fatalf("%d reloads, want 1", got)
	}
}

func TestServeOctaneStartsWithServeRunAndReloads(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")
	app.touch(t, devconfig.FileName, "serve:\n  server: octane\n  run: ["+app.environ[devconfig.PHPEnv]+
		", artisan, octane:start, --server=swoole, \"--port={port}\", --max-requests=7]\n")

	live, port := app.start(t)
	requireStarted(t, live, serveName)

	address := serve.DefaultHost + ":" + strconv.Itoa(port)
	serving := statusPrefix + "serving with octane (swoole) on http://" + address +
		", reload on change (serve.server in laraveld.yaml, OCTANE_SERVER=swoole, serve.run in laraveld.yaml)\n"

	if !strings.HasPrefix(live.stderr.String(), serving) {
		t.Fatalf("stderr %q does not start with the status line %q", live.stderr, serving)
	}

	app.awaitLog(t, fakeStarted, 1)

	wantStart := fakeStarted + " artisan octane:start --server=swoole --port=" + strconv.Itoa(
		port,
	) + " --max-requests=7"
	if got := app.logLines(t)[0]; got != wantStart {
		t.Fatalf("the server ran %q, want %q", got, wantStart)
	}

	app.touch(t, changedPath, "<?php\n")
	requireReloadFor(t, live, supervise.Reloaded, changedPath)

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

func TestServeRunRejectsWhatItDoesNotApplyTo(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")
	app.touch(t, devconfig.FileName, "serve:\n  server: octane\n  run: [php, artisan, octane:start]\n")

	cases := []struct {
		args []string
		want string
	}{
		{
			args: []string{"--" + serverFlag, string(devconfig.ServerArtisan)},
			want: "--" + serverFlag + ": serve.run applies only to",
		},
		{
			args: []string{"--" + serverFlag, string(devconfig.ServerFrankenPHP)},
			want: "--" + serverFlag + ": serve.run applies only to",
		},
		{args: []string{"--" + workersFlag, "4"}, want: "--" + workersFlag + " does not apply to octane (swoole)"},
	}

	for _, misuse := range cases {
		process := testHost(t, false, app.environ, new(fakeServer).serve)

		got := runWith(t, process, slices.Concat([]string{"-C", app.root, serveName}, misuse.args)...)
		if got.exit != exitUsage || !strings.Contains(got.stderr, misuse.want) {
			t.Errorf("%v: exit = %d, stderr = %q; want %d with %q", misuse.args, got.exit, got.stderr, exitUsage,
				misuse.want)
		}
	}
}

func TestServeOctaneFrankenPHPRunsFrankenPHPInPlaceOfTheManager(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "frankenphp")
	bin := t.TempDir()
	writeExecutable(t, filepath.Join(bin, "frankenphp"), fakeFrankenPHP)
	app.environ[pathVar] = bin + string(os.PathListSeparator) + app.environ[pathVar]

	live, process := startBinary(t, app.environ,
		"-C", app.root, jsonArg, serveName, "--"+portFlag, strconv.Itoa(testnet.FreePort(t)))
	started := requireStarted(t, live, serveName)
	app.awaitLog(t, fakeFrankenPHPRun, 1)

	want := []string{
		fakeStarted + " artisan octane:start --server=frankenphp",
		fakeManagerStopped,
		fakeFrankenPHPRun + " run -c Caddyfile console",
	}
	if got := app.logLines(t); len(got) != len(want) || !strings.HasPrefix(got[0], want[0]) || got[1] != want[1] ||
		got[2] != want[2] {
		t.Fatalf("log %q, want %q: frankenphp run started once the manager is gone, logging to the console",
			got, want)
	}

	if status := app.status(t); len(status) != 1 || status[0].PID != started.PID {
		t.Fatalf("status parts %+v, want serve at the frankenphp group %d", status, started.PID)
	}

	app.touch(t, changedPath, "<?php\n")
	requireRestartFor(t, live, changedPath)
	app.awaitLog(t, fakeFrankenPHPRun, 2)

	app.touch(t, laravel.DotEnv, "OCTANE_SERVER=frankenphp\nAPP_DEBUG=true\n")
	requireRestartFor(t, live, laravel.DotEnv)
	app.awaitLog(t, fakeFrankenPHPRun, 3)

	sendSignal(t, process, syscall.SIGTERM)

	if exit := live.wait(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	testwait.Gone(t, started.PID)

	if got := app.count(t, fakeReloaded); got != 0 {
		t.Fatalf("%d reloads, want none", got)
	}
}

func TestServeOctaneFrankenPHPHasNoReload(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "frankenphp")
	process := testHost(t, false, app.environ, new(fakeServer).serve)

	got := runWith(t, process, "-C", app.root, serveName, "--"+onChangeFlag, string(devconfig.OnChangeReload))
	if got.exit != exitUsage || !strings.Contains(got.stderr, "the server has no reload") {
		t.Fatalf("exit = %d, stderr = %q; want %d naming the missing reload", got.exit, got.stderr, exitUsage)
	}
}

func TestServeFailedReloadFallsBackToRestart(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")
	app.environ[fakeReloadEnv] = "1"
	live, _ := app.start(t)
	requireStarted(t, live, serveName)

	app.touch(t, changedPath, "<?php\n")
	requireReloadFor(t, live, supervise.ReloadFailed, changedPath)
	requireRestartFor(t, live, changedPath)

	status := app.status(t)
	if len(status) != 1 || status[0].Reloads != 0 || status[0].Restarts != 1 || status[0].LastReloadError == "" {
		t.Fatalf("status parts %+v, want serve restarted after a failed reload", status)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	if got := app.count(t, fakeReloaded); got != 1 {
		t.Fatalf("%d reloads, want 1", got)
	}
}

func TestServeOnChangeRestartOverridesReload(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")
	live, _ := app.start(t, "--"+onChangeFlag, string(devconfig.OnChangeRestart))
	requireStarted(t, live, serveName)

	app.touch(t, changedPath, "<?php\n")
	requireRestartFor(t, live, changedPath)

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

func TestServeExternalReloadRunsTheReloadCommand(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")
	app.touch(
		t,
		devconfig.FileName,
		"serve:\n  reload: ["+app.environ[devconfig.PHPEnv]+", artisan, octane:reload]\n",
	)

	live := startRunWith(t, app.environ, "-C", app.root, serveName)
	status := statusPrefix + "watching for changes, reload on change with " + app.environ[devconfig.PHPEnv] +
		" artisan octane:reload (serve.reload in " + devconfig.FileName + " without serve.run)\n"

	testwait.Untilf(t, func() bool { return strings.HasPrefix(live.stderr.String(), status) },
		"stderr starts with the watching status line %q", status)

	app.touch(t, changedPath, "<?php\n")
	app.awaitLog(t, fakeReloaded, 1)

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	if app.count(t, fakeStarted) != 0 {
		t.Fatal("serve started a server without serve.run")
	}
}

func TestServeStampsEventsAndItsStartWithTheHostClock(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")
	app.touch(t, devconfig.FileName,
		"serve:\n  reload: ["+app.environ[devconfig.PHPEnv]+", artisan, octane:reload]\n")

	start := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)
	fake := clocktest.New(start)
	live := startRunOn(t, fake, app.environ, "-C", app.root, jsonArg, serveName)

	if started := requireStarted(t, live, serveName); !started.At.Equal(start) {
		t.Fatalf("started at %s, want the host clock's %s", started.At, start)
	}

	got := app.run(t, jsonArg, statusName)

	var status rundir.Status

	err := json.Unmarshal([]byte(got.stdout), &status)
	if err != nil || len(status.Commands) != 1 || !status.Commands[0].StartedAt.Equal(start) {
		t.Fatalf("status %q (%v), want one command started at %s", got.stdout, err, start)
	}

	fake.Advance(time.Minute)
	app.touch(t, changedPath, "<?php\n")

	if reloaded := nextEvent(t, live); reloaded.Event != supervise.Reloaded || !reloaded.At.Equal(fake.Now()) {
		t.Fatalf("event %+v, want reloaded at %s", reloaded, fake.Now())
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

func TestServeSecondSignalKillsAReloadInFlight(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")
	pidFile := filepath.Join(t.TempDir(), "reload.pid")
	reload := writeExecutable(t, filepath.Join(t.TempDir(), "reload"),
		"#!/bin/sh\ntrap '' TERM\necho $$ > \"$"+fakeReloadPIDEnv+"\"\nexec sleep 60\n")
	app.environ[fakeReloadPIDEnv] = pidFile
	app.touch(t, devconfig.FileName, "serve:\n  reload: ["+reload+"]\n")

	signals := make(chan os.Signal, signalBuffer)
	live := startLive(t, app.environ, func(ctx context.Context, process host) int {
		return runSignalled(ctx, []string{"-C", app.root, serveName}, process, signals)
	})

	testwait.Untilf(t, func() bool { return strings.Contains(live.stderr.String(), "watching for changes") },
		"serve watches for changes; stderr: %s", live.stderr)
	app.touch(t, changedPath, "<?php\n")

	var pid int

	testwait.Untilf(t, func() bool {
		raw, err := os.ReadFile(pidFile) //nolint:gosec // G304: the pid file is the test's own
		if err != nil {
			return false
		}

		pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))

		return err == nil
	}, "the reload command writes its pid")

	signalled := time.Now()

	signals <- syscall.SIGTERM

	signals <- syscall.SIGINT

	if exit := live.wait(); exit != exitInterrupted {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitInterrupted, live.stderr)
	}

	if took := time.Since(signalled); took >= defaultGrace {
		t.Fatalf("serve exited %v after the second signal, past the reload's grace: it was not killed", took)
	}

	if testwait.Alive(t, -pid) {
		t.Fatalf("the reload's process group %d outlived the second signal", pid)
	}
}

func TestServePortInUseFailsBeforeStarting(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")
	_, port := testnet.Listen(t)

	process := testHost(t, false, app.environ, new(fakeServer).serve)
	got := runWith(t, process, "-C", app.root, serveName, "--"+portFlag, strconv.Itoa(port))

	if got.exit != exitFailure || !strings.Contains(got.stderr, errPortInUse.Error()) {
		t.Fatalf("exit = %d, stderr = %q; want %d and the port in use", got.exit, got.stderr, exitFailure)
	}

	_, err := os.Stat(app.log)
	if err == nil {
		t.Fatalf("the server was started: %q", app.logLines(t))
	}
}

func TestServePortPrecedence(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")
	app.touch(t, laravel.DotEnv, "OCTANE_SERVER=swoole\nOCTANE_PORT=1\n")
	_, held := testnet.Listen(t)
	app.environ[serve.PortVar] = strconv.Itoa(held)

	process := testHost(t, false, app.environ, new(fakeServer).serve)
	got := runWith(t, process, "-C", app.root, serveName)

	if got.exit != exitFailure || !strings.Contains(got.stderr, ":"+strconv.Itoa(held)+" "+errPortInUse.Error()) {
		t.Fatalf("exit = %d, stderr = %q; want $PORT %d chosen over OCTANE_PORT", got.exit, got.stderr, held)
	}

	process = testHost(t, false, app.environ, new(fakeServer).serve)
	got = runWith(t, process, "-C", app.root, serveName, "--"+portFlag, "70000")

	if got.exit != exitUsage || !strings.Contains(got.stderr, "--"+portFlag+"=70000") {
		t.Fatalf("exit = %d, stderr = %q; want --port chosen over $PORT and rejected", got.exit, got.stderr)
	}
}

func TestServeInvalidPortIsAUsageErrorBeforeDetection(t *testing.T) {
	t.Parallel()

	withoutOctane := newFakePHPApp(t, plainLockJSON)
	externalReload := newFakeApp(t, "swoole")
	externalReload.touch(t, devconfig.FileName, "serve:\n  reload: ["+externalReload.environ[devconfig.PHPEnv]+"]\n")

	for _, run := range []struct {
		app  fakeApp
		args []string
	}{
		{app: withoutOctane, args: []string{serveName, "--" + serverFlag, string(devconfig.ServerOctane)}},
		{app: externalReload, args: []string{serveName}},
	} {
		process := testHost(t, false, run.app.environ, new(fakeServer).serve)
		got := runWith(t, process, slices.Concat([]string{"-C", run.app.root}, run.args,
			[]string{"--" + portFlag, "70000"})...)

		want := "--" + portFlag + "=70000 " + errPortRange.Error()
		if got.exit != exitUsage || !strings.Contains(got.stderr, want) {
			t.Errorf("%v: exit = %d, stderr = %q; want %d and %q", run.args, got.exit, got.stderr, exitUsage, want)
		}
	}
}

func TestServePlansOctanePortAndHostFromConfig(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")
	app.touch(t, filepath.Join("config", "octane.php"),
		"<?php\n\nreturn ['server' => 'swoole', 'port' => 8123, 'host' => '0.0.0.0'];\n")
	app.touch(t, laravel.DotEnv, "OCTANE_SERVER=swoole\nOCTANE_PORT=9000\nOCTANE_HOST=127.0.0.2\n")

	env := newEnv(testHost(t, false, app.environ, new(fakeServer).serve))
	env.dir = app.root

	loaded, err := env.loadApp()
	if err != nil {
		t.Fatal(err)
	}

	plan, err := planServe(env, loaded, configuredServe(loaded.cfg.Serve))
	if err != nil {
		t.Fatal(err)
	}

	if plan.options.Port != 8123 || plan.options.Host != "0.0.0.0" {
		t.Fatalf("planned %s:%d, want octane.port and octane.host over the .env keys", plan.options.Host,
			plan.options.Port)
	}
}

func TestServeUsageErrors(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")

	for _, args := range [][]string{
		{serveName, "--" + serverFlag, "nginx"},
		{serveName, "--" + onChangeFlag, "sometimes"},
		{serveName, "--" + workersFlag, "0"},
		{serveName, "--" + serverFlag, "artisan", "--" + workersFlag, "4"},
		{serveName, "--" + serverFlag, "artisan", "--" + onChangeFlag, "reload"},
		{serveName, extraArg},
	} {
		process := testHost(t, false, app.environ, new(fakeServer).serve)

		got := runWith(t, process, append([]string{"-C", app.root}, args...)...)
		if got.exit != exitUsage {
			t.Errorf("%v: exit = %d, want %d; stderr = %s", args, got.exit, exitUsage, got.stderr)
		}
	}
}

func TestInvalidFlagValuesNameTheFlag(t *testing.T) {
	t.Parallel()

	app := newFakeApp(t, "swoole")
	queueRoot := queueApp(t, "1")

	cases := []struct {
		args []string
		flag string
	}{
		{args: []string{"-C", app.root, serveName, "--" + workersFlag, "0"}, flag: workersFlag},
		{args: []string{"-C", queueRoot, queueName, "--" + maxFlag, "0"}, flag: maxFlag},
		{args: []string{"-C", queueRoot, queueName, "--" + minFlag, "2", "--" + maxFlag, "1"}, flag: minFlag},
		{args: []string{"-C", app.root, "--" + envFlag, "../x", serveName}, flag: envFlag},
	}

	for _, misuse := range cases {
		got := runWith(t, testHost(t, false, app.environ, new(fakeServer).serve), misuse.args...)
		if got.exit != exitUsage || !strings.Contains(got.stderr, "--"+misuse.flag+": ") ||
			strings.Contains(got.stderr, devconfig.FileName) {
			t.Errorf(
				"%v: exit = %d, stderr = %q; want %d naming --%s",
				misuse.args,
				got.exit,
				got.stderr,
				exitUsage,
				misuse.flag,
			)
		}
	}
}
