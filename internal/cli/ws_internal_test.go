package cli

import (
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/testnet"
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
	port := testnet.FreePort(t)
	app.touch(t, laravel.DotEnv, ws.PortEnv+"="+strconv.Itoa(port)+"\n")

	live := startRunWith(t, app.environ, "-C", app.root, jsonArg, wsName, "--"+debugFlag, "--", "--hostname=localhost")
	started := requireStarted(t, live, wsName)

	address := serve.DefaultHost + ":" + strconv.Itoa(port)
	status := statusPrefix + "serving websockets with reverb on ws://" + address +
		", restart on change (laravel/reverb in composer.lock)\n"

	if !strings.HasPrefix(live.stderr.String(), status) {
		t.Fatalf("stderr %q does not start with the status line %q", live.stderr, status)
	}

	app.awaitLog(t, fakeStarted, 1)

	wantStart := fakeStarted + " artisan reverb:start --host=" + serve.DefaultHost + " --port=" + strconv.Itoa(port) +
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

// reverbPackageConfig is the servers section of laravel/reverb's
// config/reverb.php (verified at 1.x main), as the package ships it.
const reverbPackageConfig = `<?php

return [
    'default' => env('REVERB_SERVER', 'reverb'),
    'servers' => [
        'reverb' => [
            'host' => env('REVERB_SERVER_HOST', '0.0.0.0'),
            'port' => env('REVERB_SERVER_PORT', 8080),
            'path' => env('REVERB_SERVER_PATH', ''),
            'hostname' => env('REVERB_HOST'),
        ],
    ],
];
`

type wsPrecedence struct {
	name     string
	request  wsRequest
	files    laraveltest.Files
	env      map[string]string
	wantHost string
	wantPort int
}

func TestWSHostAndPortPrecedence(t *testing.T) {
	t.Parallel()

	for _, precedence := range slices.Concat(wsEnvPrecedence(), wsConfigPrecedence()) {
		files := laraveltest.Files{laravel.ComposerLockFile: reverbLockJSON}
		maps.Copy(files, precedence.files)

		environ := make([]string, 0, len(precedence.env))
		for key, value := range precedence.env {
			environ = append(environ, key+"="+value)
		}

		project := laraveltest.New(t, laraveltest.App(t, files), laravel.Options{
			EnvName: "", PHP: nil, Cache: nil, ProcessEnv: environLookup(environ),
		})

		app := loadedApp{
			root:    project.Root(),
			cfg:     devconfig.Defaults(),
			files:   nil,
			groups:  queue.DetectedGroups{},
			php:     devconfig.Command{"php"},
			project: project,
			include: nil,
			env:     appEnv(project),
		}

		profile, err := ws.Choose(project, app.cfg.WS)
		if err != nil {
			t.Fatalf("%s: %v", precedence.name, err)
		}

		got, err := precedence.request.options(app, profile.ListenKeys)
		if err != nil {
			t.Errorf("%s: %v", precedence.name, err)

			continue
		}

		if got.Host != precedence.wantHost || got.Port != precedence.wantPort {
			t.Errorf("%s: %s:%d, want %s:%d", precedence.name, got.Host, got.Port, precedence.wantHost,
				precedence.wantPort)
		}
	}
}

func wsEnvPrecedence() []wsPrecedence {
	unset := configuredWS()
	underUp := stackWS()
	reverbEnv := map[string]string{ws.HostEnv: anyHost, ws.PortEnv: "6001"}
	withPort := map[string]string{ws.HostEnv: anyHost, ws.PortEnv: "6001", serve.PortVar: "7000"}
	onlyPort := map[string]string{serve.PortVar: "7000"}
	flags := wsRequest{host: "::1", port: 9000, portVars: wsPortVars(), debug: false, extra: nil}

	return []wsPrecedence{
		{"defaults", unset, nil, nil, serve.DefaultHost, ws.DefaultPort},
		{"reverb keys", unset, nil, reverbEnv, anyHost, 6001},
		{"$PORT over the reverb port", unset, nil, withPort, anyHost, 7000},
		{"$PORT alone", unset, nil, onlyPort, serve.DefaultHost, 7000},
		{"under up the reverb port over $PORT", underUp, nil, withPort, anyHost, 6001},
		{"under up $PORT is not ws's", underUp, nil, onlyPort, serve.DefaultHost, ws.DefaultPort},
		{"flags over everything", flags, nil, withPort, "::1", 9000},
	}
}

func wsConfigPrecedence() []wsPrecedence {
	unset := configuredWS()
	packageFile := filepath.ToSlash(laravel.VendorConfigFile(laravel.ReverbPackage, "reverb"))
	onlyPackage := laraveltest.Files{packageFile: reverbPackageConfig}
	packageAndEnv := laraveltest.Files{
		packageFile:    reverbPackageConfig,
		laravel.DotEnv: ws.HostEnv + "=10.0.0.1\n" + ws.PortEnv + "=6003\n",
	}
	published := laraveltest.Files{
		packageFile: reverbPackageConfig,
		filepath.ToSlash(ws.ConfigFile()): `<?php return ['servers' => ['reverb' => ` +
			`['host' => '192.168.0.2', 'port' => 6002]]];`,
	}
	publishedStub := laraveltest.Files{
		packageFile:                       reverbPackageConfig,
		filepath.ToSlash(ws.ConfigFile()): reverbPackageConfig,
	}
	reverbEnv := map[string]string{ws.HostEnv: anyHost, ws.PortEnv: "6001"}

	return []wsPrecedence{
		{"only the package config", unset, onlyPackage, nil, serve.DefaultHost, ws.DefaultPort},
		{"the package config reading the process", unset, onlyPackage, reverbEnv, anyHost, 6001},
		{"the package config reading .env", unset, packageAndEnv, nil, "10.0.0.1", 6003},
		{"a published config over the environment", unset, published, reverbEnv, "192.168.0.2", 6002},
		{"a published stub on its defaults", unset, publishedStub, nil, anyHost, ws.DefaultPort},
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

func TestWSInvalidPortIsAUsageErrorWithoutAServer(t *testing.T) {
	t.Parallel()

	app := newFakePHPApp(t, plainLockJSON)
	process := testHost(t, false, app.environ, new(fakeServer).serve)
	got := runWith(t, process, "-C", app.root, wsName, "--"+portFlag, "70000")

	if got.exit != exitUsage || !strings.Contains(got.stderr, errPortRange.Error()) {
		t.Fatalf("exit = %d, stderr = %q; want %d and %q", got.exit, got.stderr, exitUsage, errPortRange)
	}
}

func TestWSPortInUseFailsBeforeStarting(t *testing.T) {
	t.Parallel()

	app := newFakePHPApp(t, reverbLockJSON)
	_, port := testnet.Listen(t)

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
