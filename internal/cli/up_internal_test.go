package cli

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/testnet"
	"github.com/stubbedev/laraveld/internal/testwait"
	"github.com/stubbedev/laraveld/internal/ws"
	"github.com/stubbedev/laraveld/version"
)

const (
	partA      = "alpha"
	partB      = "beta"
	partOutput = "hello from the part"
)

func stackApp(t *testing.T, composerLock string) fakeApp {
	t.Helper()

	app := newFakePHPApp(t, composerLock)
	part := func(name string) string {
		command, err := json.Marshal(devconfig.Command{"sh", "-c", "echo " + partOutput + "; exec sleep 300"})
		if err != nil {
			t.Fatal(err)
		}

		return "  " + name + ":\n    run: " + string(command) + "\n"
	}

	app.touch(t, devconfig.FileName, "processes:\n"+part(partA)+part(partB))
	app.environ[rundir.StateHomeEnv] = testfs.ShortTempDir(t)
	app.environ[serve.PortVar] = strconv.Itoa(testnet.FreePort(t))

	return app
}

func (a fakeApp) up(t *testing.T, args ...string) *liveRun {
	t.Helper()

	return startRunWith(t, a.environ, append([]string{"-C", a.root, upName}, args...)...)
}

func awaitEvents(t *testing.T, live *liveRun, kind supervise.Kind, names ...string) map[string]eventLine {
	t.Helper()

	seen := map[string]eventLine{}

	for len(seen) < len(names) {
		event := nextEvent(t, live)
		if event.Event == supervise.Restarted && event.Name != names[0] {
			t.Fatalf("%s restarted while waiting for %s %v; stderr: %s", event.Name, kind, names, live.stderr)
		}

		if event.Event == kind {
			seen[event.Name] = event
		}
	}

	return seen
}

func TestUpStartsEveryPartAndRestartsOnlyTheOneThatDied(t *testing.T) {
	t.Parallel()

	app := stackApp(t, plainLockJSON)
	live := app.up(t, jsonArg)

	started := awaitEvents(t, live, supervise.Started, serveName, partA, partB)
	awaitStderr(t, live, partA+strings.Repeat(" ", len(version.Name)-len(partA))+" | "+partOutput)

	err := syscall.Kill(started[partA].PID, syscall.SIGKILL)
	if err != nil {
		t.Fatal(err)
	}

	restarted := awaitEvents(t, live, supervise.Restarted, partA)

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	for _, event := range []eventLine{started[serveName], started[partB], restarted[partA]} {
		testwait.Gone(t, event.PID)
	}
}

func awaitStderr(t *testing.T, live *liveRun, want string) {
	t.Helper()

	testwait.Untilf(t, func() bool { return strings.Contains(live.stderr.String(), want) }, "stderr has %q", want)
}

func TestUpPrefixesChildOutputOnStdout(t *testing.T) {
	t.Parallel()

	app := stackApp(t, plainLockJSON)
	live := app.up(t, "--"+onlyFlag, partB)

	want := partB + strings.Repeat(" ", len(version.Name)-len(partB)) + " | " + partOutput
	if line := live.line(); line != want {
		t.Fatalf("stdout line %q, want %q", line, want)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	if !strings.Contains(live.stderr.String(), version.Name+" | "+partB+": "+string(supervise.Stopped)) {
		t.Fatalf("stderr %q lacks the stop line of %s", live.stderr, partB)
	}
}

func TestASecondUpIsRefusedWhileTheFirstRuns(t *testing.T) {
	t.Parallel()

	app := stackApp(t, plainLockJSON)
	live := app.up(t, jsonArg, "--"+onlyFlag, partA)
	awaitEvents(t, live, supervise.Started, partA)

	got := runWith(t, testHost(t, false, app.environ, new(fakeServer).serve), "-C", app.root, upName)
	if got.exit != exitFailure || !strings.Contains(got.stderr, "pid "+strconv.Itoa(os.Getpid())) ||
		!strings.Contains(got.stderr, version.Name+" "+statusName) {
		t.Fatalf("exit = %d, stderr = %q; want %d naming the first up's pid and %s", got.exit, got.stderr,
			exitFailure, statusName)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

func TestUpPortClashFailsBeforeAnyProcessStarts(t *testing.T) {
	t.Parallel()

	app := stackApp(t, reverbLockJSON)
	app.environ[ws.PortEnv] = app.environ[serve.PortVar]

	got := runWith(t, testHost(t, false, app.environ, new(fakeServer).serve), "-C", app.root, upName)
	if got.exit != exitFailure || !strings.Contains(got.stderr, errPortClash.Error()) {
		t.Fatalf("exit = %d, stderr = %q; want %d and a port clash", got.exit, got.stderr, exitFailure)
	}

	_, err := os.Stat(app.log)
	if err == nil {
		t.Fatalf("a server was started: %q", app.logLines(t))
	}
}

func TestUpGivesPortToServeOnlyAndWSItsOwn(t *testing.T) {
	t.Parallel()

	const appPort, reverbPort = 8000, 6001

	cases := []struct {
		name   string
		env    map[string]string
		wantWS int
	}{
		{"default ws port", map[string]string{}, ws.DefaultPort},
		{"reverb port", map[string]string{ws.PortEnv: strconv.Itoa(reverbPort)}, reverbPort},
	}

	for _, planned := range cases {
		app := stackApp(t, reverbLockJSON)
		app.environ[serve.PortVar] = strconv.Itoa(appPort)
		maps.Copy(app.environ, planned.env)

		env := newEnv(testHost(t, false, app.environ, new(fakeServer).serve))
		env.dir = app.root

		loaded, err := env.loadApp()
		if err != nil {
			t.Fatal(err)
		}

		parts, err := stack.Plan(loaded.project, loaded.cfg, loaded.groups, []string{serveName, wsName}, nil)
		if err != nil {
			t.Fatal(err)
		}

		units, err := planUnits(env, loaded, stack.Bundle(parts))
		if err != nil {
			t.Fatalf("%s: plan the units: %v", planned.name, err)
		}

		ports := map[string]int{}

		for _, unit := range units {
			for _, part := range unit.plannedPart.parts {
				ports[part.Name] = part.Port
			}
		}

		want := map[string]int{serveName: appPort, wsName: planned.wantWS}
		if !maps.Equal(ports, want) {
			t.Errorf("%s: up planned ports %v, want %v", planned.name, ports, want)
		}

		standalone, err := chooseAndPlanWS(env, loaded, configuredWS())
		if err != nil || standalone.options.Port != appPort {
			t.Errorf("%s: standalone ws port %d, %v; want $%s %d", planned.name, standalone.options.Port, err,
				serve.PortVar, appPort)
		}
	}
}

func TestUpGivesPortToServeOnly(t *testing.T) {
	t.Parallel()

	const seen = "PORT=${" + serve.PortVar + "-unset}"

	app := stackApp(t, plainLockJSON)
	app.environ[devconfig.PHPEnv] = writeExecutable(t, filepath.Join(t.TempDir(), "php"),
		"#!/bin/sh\n[ \"$2\" = serve ] || exit 64\necho \""+seen+"\" >> \"$"+fakeLogEnv+"\"\nexec sleep 300\n")

	command, err := json.Marshal(devconfig.Command{"sh", "-c", "echo \"" + seen + "\"; exec sleep 300"})
	if err != nil {
		t.Fatal(err)
	}

	app.touch(t, devconfig.FileName, "processes:\n  "+partA+":\n    run: "+string(command)+"\n")

	live := app.up(t, jsonArg)
	awaitEvents(t, live, supervise.Started, serveName, partA)
	awaitStderr(t, live, partA+strings.Repeat(" ", len(version.Name)-len(partA))+" | PORT=unset")
	testwait.Untilf(t, func() bool {
		raw, err := os.ReadFile(app.log)

		return err == nil && strings.Contains(string(raw), "PORT="+app.environ[serve.PortVar])
	}, "%s sees $%s", serveName, serve.PortVar)

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

func TestUpUnknownPartIsNotFoundWithTheList(t *testing.T) {
	t.Parallel()

	app := stackApp(t, plainLockJSON)

	got := runWith(t, testHost(t, false, app.environ, new(fakeServer).serve), "-C", app.root, upName,
		"--"+exceptFlag, "nope")
	if got.exit != exitNotFound || !strings.Contains(got.stderr, stack.ErrUnknownPart.Error()) ||
		!strings.Contains(got.stderr, strings.Join([]string{serveName, partA, partB}, ", ")) {
		t.Fatalf("exit = %d, stderr = %q; want %d and the parts", got.exit, got.stderr, exitNotFound)
	}
}

func TestUpUnknownPartWithAnotherPlanningErrorFails(t *testing.T) {
	t.Parallel()

	app := withUnmappableHorizon(t, stackApp(t, horizonLockJSON))

	got := runWith(t, testHost(t, false, app.environ, new(fakeServer).serve), "-C", app.root, upName,
		"--"+exceptFlag, "nope")
	if got.exit != exitFailure || !strings.Contains(got.stderr, stack.ErrUnknownPart.Error()) {
		t.Fatalf("exit = %d, stderr = %q; want %d and the unknown part", got.exit, got.stderr, exitFailure)
	}

	assertHorizonError(t, upName, got)
}

func TestEscalateStopsThenKills(t *testing.T) {
	t.Parallel()

	signals := make(chan os.Signal, signalBuffer)
	done := make(chan struct{})
	steps := make(chan string, signalBuffer)
	finished := make(chan struct{})

	go func() {
		escalate(signals, done, func() { steps <- "stop" }, func() { steps <- "kill" })
		close(finished)
	}()

	signals <- syscall.SIGTERM

	if step := <-steps; step != "stop" {
		t.Fatalf("first signal ran %s, want stop", step)
	}

	signals <- syscall.SIGINT

	if step := <-steps; step != "kill" {
		t.Fatalf("second signal ran %s, want kill", step)
	}

	<-finished
	close(done)
}

func TestEscalateEndsWhenTheCommandIsDone(t *testing.T) {
	t.Parallel()

	done := make(chan struct{})
	finished := make(chan struct{})

	go func() {
		escalate(make(chan os.Signal), done, func() { t.Error("a step ran without a signal") })
		close(finished)
	}()

	close(done)
	<-finished
}

func TestGroupSetKillsEveryLiveGroupAndRefusesNewOnes(t *testing.T) {
	t.Parallel()

	groups := newGroupSet()
	spec := childSpec(&Env{
		process: testHost(t, false, nil, nil), dir: "", envName: "", json: false, plain: false,
		quiet: false,
	}, t.TempDir(), []string{"sleep", "300"}, nil)

	group, err := groups.start(spec)
	if err != nil {
		t.Fatal(err)
	}

	err = groups.kill()
	if err != nil {
		t.Fatal(err)
	}

	if code := group.ExitCode(); code != 128+int(syscall.SIGKILL) {
		t.Fatalf("exit code %d, want killed", code)
	}

	_, err = groups.start(spec)
	if err == nil {
		t.Fatal("a group started after kill")
	}
}
