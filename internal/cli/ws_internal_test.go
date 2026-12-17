package cli

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/testwait"
	"github.com/stubbedev/laraveld/internal/ws"
)

const (
	reverbLockJSON = `{"packages": [{"name": "laravel/reverb", "version": "v1.4.0"}], "packages-dev": []}`
	plainLockJSON  = `{"packages": [{"name": "laravel/framework", "version": "v12.0.0"}], "packages-dev": []}`
)

func TestWSRestartsReverbOnChangeAndStopsItsGroup(t *testing.T) {
	t.Parallel()

	app := newFakePHPApp(t, reverbLockJSON)
	port := testPort(t)
	app.touch(t, laravel.DotEnv, ws.PortEnv+"="+strconv.Itoa(port)+"\n")

	live := startRunWith(t, app.environ, "-C", app.root, jsonArg, wsName, "--"+debugFlag, "--", "--hostname=localhost")
	started := requireStarted(t, live, wsName)

	address := defaultHost + ":" + strconv.Itoa(port)
	status := statusPrefix + "serving websockets with reverb on ws://" + address +
		", restart on change (laravel/reverb in composer.lock)\n"

	if !strings.HasPrefix(live.stderr.String(), status) {
		t.Fatalf("stderr %q does not start with the status line %q", live.stderr, status)
	}

	app.awaitLog(t, fakeStarted, 1)

	wantStart := fakeStarted + " artisan reverb:start --host=" + defaultHost + " --port=" + strconv.Itoa(port) +
		" --debug --hostname=localhost"
	if got := app.logLines(t)[0]; got != wantStart {
		t.Fatalf("the server ran %q, want %q", got, wantStart)
	}

	app.touch(t, changedPath, "<?php\n")
	restarted := requireRestartFor(t, live, changedPath)
	app.awaitLog(t, fakeStarted, 2)

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	for _, pid := range []int{started.PID, restarted.PID} {
		if pid == 0 {
			t.Fatalf("events %+v and %+v lack a pid", started, restarted)
		}

		testwait.Gone(t, pid)
	}
}

func TestWSHostAndPortPrecedence(t *testing.T) {
	t.Parallel()

	unset := configuredWS()
	underUp := stackWS()
	reverbEnv := map[string]string{ws.HostEnv: anyHost, ws.PortEnv: "6001"}
	withPort := map[string]string{ws.HostEnv: anyHost, ws.PortEnv: "6001", serve.PortVar: "7000"}
	onlyPort := map[string]string{serve.PortVar: "7000"}

	cases := []struct {
		name     string
		request  wsRequest
		env      map[string]string
		wantHost string
		wantPort int
	}{
		{"defaults", unset, nil, defaultHost, ws.DefaultPort},
		{"reverb keys", unset, reverbEnv, anyHost, 6001},
		{"$PORT over the reverb port", unset, withPort, anyHost, 7000},
		{"$PORT alone", unset, onlyPort, defaultHost, 7000},
		{"under up the reverb port over $PORT", underUp, withPort, anyHost, 6001},
		{"under up $PORT is not ws's", underUp, onlyPort, defaultHost, ws.DefaultPort},
		{
			"flags over everything",
			wsRequest{host: "::1", port: 9000, portKeys: wsPortKeys(), debug: false, extra: nil},
			withPort,
			"::1",
			9000,
		},
	}

	for _, precedence := range cases {
		app := loadedApp{
			root:    "",
			cfg:     devconfig.Defaults(),
			files:   nil,
			groups:  queue.DetectedGroups{},
			php:     devconfig.Command{"php"},
			project: nil,
			include: nil,
			env:     func(key string) string { return precedence.env[key] },
		}

		got, err := precedence.request.options(app)
		if err != nil {
			t.Errorf("%s: %v", precedence.name, err)

			continue
		}

		if got.Host != precedence.wantHost || got.Port != precedence.wantPort {
			t.Errorf(
				"%s: %s:%d, want %s:%d",
				precedence.name,
				got.Host,
				got.Port,
				precedence.wantHost,
				precedence.wantPort,
			)
		}
	}
}

func TestWSWithoutAServerIsNotFound(t *testing.T) {
	t.Parallel()

	app := newFakePHPApp(t, plainLockJSON)
	process := testHost(t, false, app.environ, new(fakeServer).serve)
	got := runWith(t, process, "-C", app.root, wsName)

	if got.exit != exitNotFound || !strings.Contains(got.stderr, ws.ErrNotFound.Error()) {
		t.Fatalf("exit = %d, stderr = %q; want %d and %q", got.exit, got.stderr, exitNotFound, ws.ErrNotFound)
	}
}

func TestWSPortInUseFailsBeforeStarting(t *testing.T) {
	t.Parallel()

	app := newFakePHPApp(t, reverbLockJSON)
	_, port := listen(t)

	process := testHost(t, false, app.environ, new(fakeServer).serve)
	got := runWith(t, process, "-C", app.root, wsName, "--"+portFlag, strconv.Itoa(port))

	if got.exit != exitFailure || !strings.Contains(got.stderr, errPortInUse.Error()) {
		t.Fatalf("exit = %d, stderr = %q; want %d and the port in use", got.exit, got.stderr, exitFailure)
	}
}

func TestWSUsageErrors(t *testing.T) {
	t.Parallel()

	app := newFakePHPApp(t, reverbLockJSON)
	app.touch(t, devconfig.FileName, "ws:\n  run: [soketi, start]\n")

	for _, args := range [][]string{
		{wsName, extraArg},
		{wsName, "--" + portFlag, "70000"},
		{wsName, "--" + debugFlag},
	} {
		process := testHost(t, false, app.environ, new(fakeServer).serve)

		got := runWith(t, process, append([]string{"-C", app.root}, args...)...)
		if got.exit != exitUsage {
			t.Errorf("%v: exit = %d, want %d; stderr = %s", args, got.exit, exitUsage, got.stderr)
		}
	}
}
