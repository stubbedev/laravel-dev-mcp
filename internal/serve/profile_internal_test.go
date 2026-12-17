package serve

import (
	"errors"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/watch"
)

const (
	octaneLock    = `{"packages": [{"name": "laravel/octane", "version": "v2.6.0"}], "packages-dev": []}`
	plainLock     = `{"packages": [{"name": "laravel/framework", "version": "v12.0.0"}], "packages-dev": []}`
	octaneConfig  = "<?php\n\nreturn ['server' => env('OCTANE_SERVER', 'roadrunner')];\n"
	pinnedConfig  = "<?php\n\nreturn ['server' => 'swoole'];\n"
	frankenPHPAt  = "/usr/bin/frankenphp"
	noOctane      = "no laravel/octane in composer.lock"
	octaneInLock  = "laravel/octane in composer.lock, "
	inAppConfig   = " in config/octane.php"
	runFromConfig = "serve.run in laraveld.yaml"
	testPHP       = "php"
	phpCLI        = "php-cli"
	ipv6Loopback  = "::1"
	loopbackFlag  = "--host=127.0.0.1"
	octaneReload  = "octane:reload"
	frankenFlag   = "--server=frankenphp"
	portFlag8000  = "--port=8000"
	twoWorkers    = "--workers=2"
)

type app struct {
	lock     string
	config   string
	env      string
	caddy    bool
	onPath   bool
	settings devconfig.Serve
}

func (a app) project(t *testing.T) *laravel.Project {
	t.Helper()

	root := laraveltest.App(t, laraveltest.Files{laravel.ComposerLockFile: a.lock})

	if a.config != "" {
		testfs.Mkdir(t, filepath.Join(root, "config"))
		testfs.Write(t, filepath.Join(root, "config", "octane.php"), a.config)
	}

	if a.env != "" {
		testfs.Write(t, filepath.Join(root, laravel.DotEnv), a.env+"\n")
	}

	if a.caddy {
		testfs.Write(t, filepath.Join(root, caddyfile), "localhost\n")
	}

	return laraveltest.New(t, root, laravel.Options{EnvName: "", PHP: nil, Cache: nil, ProcessEnv: nil})
}

func (a app) lookPath(file string) (string, error) {
	if a.onPath && file == frankenPHPBin {
		return frankenPHPAt, nil
	}

	return "", exec.ErrNotFound
}

func settings(server devconfig.Server, run, reload devconfig.Command) devconfig.Serve {
	cfg := devconfig.Defaults().Serve
	cfg.Server = server
	cfg.Run = run
	cfg.Reload = reload

	return cfg
}

type detectCase struct {
	name    string
	app     app
	profile string
	managed bool
	reason  string
	err     error
}

func TestDetect(t *testing.T) {
	t.Parallel()

	cases := slices.Concat(autoCases(), octaneCases(), configuredCases())

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			profile, reason, err := Detect(test.app.project(t), test.app.settings, test.app.lookPath)
			if !errors.Is(err, test.err) {
				t.Fatalf("err = %v, want %v", err, test.err)
			}

			if profile.Name != test.profile || profile.Managed() != test.managed || reason != test.reason {
				t.Fatalf("Detect = %q managed=%v (%q), want %q managed=%v (%q)",
					profile.Name, profile.Managed(), reason, test.profile, test.managed, test.reason)
			}
		})
	}
}

func autoCases() []detectCase {
	auto := settings(devconfig.ServerAuto, nil, nil)
	artisan := string(devconfig.ServerArtisan)

	return []detectCase{
		{
			name:    "plain app",
			app:     app{lock: plainLock, config: "", env: "", caddy: false, onPath: false, settings: auto},
			profile: artisan, managed: true, reason: noOctane + ", no Caddyfile or frankenphp binary", err: nil,
		},
		{
			name:    "caddyfile",
			app:     app{lock: plainLock, config: "", env: "", caddy: true, onPath: false, settings: auto},
			profile: frankenPHPBin, managed: true, reason: "Caddyfile in the app root, " + noOctane, err: nil,
		},
		{
			name:    "frankenphp on PATH",
			app:     app{lock: plainLock, config: "", env: "", caddy: false, onPath: true, settings: auto},
			profile: frankenPHPBin, managed: true, reason: "frankenphp at " + frankenPHPAt + ", " + noOctane, err: nil,
		},
	}
}

func octaneCases() []detectCase {
	octaneApp := func(config, env string, found bool) app {
		auto := settings(devconfig.ServerAuto, nil, nil)

		return app{lock: octaneLock, config: config, env: env, caddy: found, onPath: found, settings: auto}
	}

	return []detectCase{
		{
			name: "octane on swoole from .env", app: octaneApp(octaneConfig, "OCTANE_SERVER=swoole", true),
			profile: "octane (swoole)", managed: true, reason: octaneInLock + "OCTANE_SERVER=swoole", err: nil,
		},
		{
			name: "octane on frankenphp from .env", app: octaneApp(octaneConfig, "OCTANE_SERVER=frankenphp", false),
			profile: "octane (frankenphp)", managed: true, reason: octaneInLock + "OCTANE_SERVER=frankenphp", err: nil,
		},
		{
			name: "octane on the config default", app: octaneApp(octaneConfig, "", false),
			profile: "octane (roadrunner)", managed: true,
			reason: octaneInLock + "octane.server=roadrunner" + inAppConfig, err: nil,
		},
		{
			name: "octane config pinned over .env", app: octaneApp(pinnedConfig, "OCTANE_SERVER=frankenphp", false),
			profile: "octane (swoole)", managed: true, reason: octaneInLock + "octane.server=swoole" + inAppConfig,
			err: nil,
		},
		{
			name: "octane without published config", app: octaneApp("", "", false),
			profile: "octane (roadrunner)", managed: true, reason: octaneInLock + "Octane's default server roadrunner",
			err: nil,
		},
		{
			name: "octane on an unknown server", app: octaneApp(octaneConfig, "OCTANE_SERVER=nginx", false),
			profile: "", managed: false, reason: "", err: errUnknownOctaneServer,
		},
		{
			name: "octane on an empty OCTANE_SERVER", app: octaneApp(octaneConfig, "OCTANE_SERVER=", false),
			profile: "", managed: false, reason: "", err: errUnknownOctaneServer,
		},
		{
			name: "octane without config on an empty OCTANE_SERVER", app: octaneApp("", "OCTANE_SERVER=", false),
			profile: "", managed: false, reason: "", err: errUnknownOctaneServer,
		},
	}
}

func configuredCases() []detectCase {
	run := devconfig.Command{testPHP, "-S", "{host}:{port}"}
	reload := devconfig.Command{"sudo", "systemctl", "reload", "php-fpm"}
	command := string(devconfig.ServerCommand)
	configured := func(lock, config, env string, cfg devconfig.Serve) app {
		return app{lock: lock, config: config, env: env, caddy: false, onPath: false, settings: cfg}
	}

	return []detectCase{
		{
			name: "config names artisan in an octane app",
			app: configured(octaneLock, octaneConfig, "OCTANE_SERVER=swoole",
				settings(devconfig.ServerArtisan, nil, nil)),
			profile: string(devconfig.ServerArtisan), managed: true, reason: "", err: nil,
		},
		{
			name:    "config names octane without octane",
			app:     configured(plainLock, "", "", settings(devconfig.ServerOctane, nil, nil)),
			profile: "", managed: false, reason: "", err: errOctaneMissing,
		},
		{
			name:    "serve.run beats octane",
			app:     configured(octaneLock, octaneConfig, "", settings(devconfig.ServerAuto, run, nil)),
			profile: command, managed: true, reason: runFromConfig, err: nil,
		},
		{
			name: "serve.run starts octane",
			app: configured(
				octaneLock,
				octaneConfig,
				"OCTANE_SERVER=frankenphp",
				settings(devconfig.ServerOctane, run, nil),
			),
			profile: "octane (frankenphp)",
			managed: true,
			reason:  "OCTANE_SERVER=frankenphp, " + runFromConfig,
			err:     nil,
		},
		{
			name:    "serve.run with octane without octane",
			app:     configured(plainLock, "", "", settings(devconfig.ServerOctane, run, nil)),
			profile: "", managed: false, reason: "", err: errOctaneMissing,
		},
		{
			name:    "serve.reload without serve.run",
			app:     configured(plainLock, "", "", settings(devconfig.ServerCommand, nil, reload)),
			profile: command, managed: false, reason: "serve.reload in laraveld.yaml without serve.run", err: nil,
		},
		{
			name:    "command without a command",
			app:     configured(plainLock, "", "", settings(devconfig.ServerCommand, nil, nil)),
			profile: "", managed: false, reason: "", err: errNoCommand,
		},
	}
}

func TestDetectNamesTheFilesOctaneServerComesFrom(t *testing.T) {
	t.Parallel()

	packageFile := filepath.ToSlash(laravel.VendorConfigFile(laravel.OctanePackage, octaneConfigName))
	cases := []struct {
		name  string
		files laraveltest.Files
		want  string
	}{
		{
			name:  "only the package config",
			files: laraveltest.Files{packageFile: octaneConfig},
			want:  octaneInLock + "octane.server=roadrunner in " + packageFile,
		},
		{
			name:  "published over the package config",
			files: laraveltest.Files{packageFile: octaneConfig, "config/octane.php": pinnedConfig},
			want:  octaneInLock + "octane.server=swoole in config/octane.php over " + packageFile,
		},
	}

	for _, test := range cases {
		files := laraveltest.Files{laravel.ComposerLockFile: octaneLock}
		maps.Copy(files, test.files)

		_, reason, err := Detect(laraveltest.Project(t, files), settings(devconfig.ServerAuto, nil, nil), exec.LookPath)
		if err != nil || reason != test.want {
			t.Errorf("%s: reason %q, %v; want %q", test.name, reason, err, test.want)
		}
	}
}

type listenCase struct {
	name    string
	config  string
	env     string
	process map[string]string
	port    string
	host    string
}

func TestOctaneListen(t *testing.T) {
	t.Parallel()

	for _, test := range listenCases() {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			project := app{
				lock: octaneLock, config: test.config, env: test.env, caddy: false, onPath: false,
				settings: settings(devconfig.ServerOctane, nil, nil),
			}.project(t)

			profile, _, err := Detect(project, settings(devconfig.ServerOctane, nil, nil), exec.LookPath)
			if err != nil {
				t.Fatalf("Detect: %v", err)
			}

			env := func(key string) string { return test.process[key] }

			if got := firstSet(profile.Lookup(env), profile.PortEnv); got != test.port {
				t.Errorf("port = %q, want %q", got, test.port)
			}

			if got := profile.Host(env); got != test.host {
				t.Errorf("host = %q, want %q", got, test.host)
			}
		})
	}
}

func listenCases() []listenCase {
	processEnv := map[string]string{octanePortEnv: "9002", octaneHostEnv: ipv6Loopback}

	return []listenCase{
		{
			name:    "config over env",
			config:  "<?php\n\nreturn ['server' => 'swoole', 'port' => 9001, 'host' => '0.0.0.0'];\n",
			env:     "",
			process: processEnv,
			port:    "9001",
			host:    "0.0.0.0",
		},
		{
			name:    "config reading .env",
			config:  "<?php\n\nreturn ['port' => env('OCTANE_PORT', 8000), 'host' => env('OCTANE_HOST', '127.0.0.1')];\n",
			env:     "OCTANE_PORT=9003",
			process: processEnv,
			port:    "9003",
			host:    "127.0.0.1",
		},
		{
			name: "env when the config sets neither", config: octaneConfig, env: "", process: processEnv,
			port: "9002", host: ipv6Loopback,
		},
		{
			name: "env without published config", config: "", env: "", process: processEnv,
			port: "9002", host: ipv6Loopback,
		},
		{
			name: "nothing set", config: "", env: "", process: map[string]string{}, port: "", host: "",
		},
	}
}

type argvCase struct {
	name    string
	profile Profile
	options Options
	argv    []string
	env     []string
	reload  []string
}

func TestArgv(t *testing.T) {
	t.Parallel()

	for _, test := range argvCases() {
		if got := test.profile.Argv(test.options); !slices.Equal(got, test.argv) {
			t.Errorf("%s: Argv = %q, want %q", test.name, got, test.argv)
		}

		if got := test.profile.Env(test.options); !slices.Equal(got, test.env) {
			t.Errorf("%s: Env = %q, want %q", test.name, got, test.env)
		}

		if (test.profile.Reload == nil) != (test.reload == nil) {
			t.Errorf("%s: has reload = %v, want %v", test.name, test.profile.Reload != nil, test.reload != nil)

			continue
		}

		if test.reload != nil && !slices.Equal(test.profile.Reload(test.options), test.reload) {
			t.Errorf("%s: Reload = %q, want %q", test.name, test.profile.Reload(test.options), test.reload)
		}
	}
}

func argvCases() []argvCase {
	local := testOptions()
	cli := Options{Host: ipv6Loopback, Port: 9000, PHP: devconfig.Command{frankenPHPBin, phpCLI}, Workers: 4}
	artisan := laravel.ArtisanFile

	return []argvCase{
		{
			name: "octane swoole", profile: octaneProfile(swoole), options: local,
			argv: []string{
				testPHP, artisan, octaneStart, "--server=swoole", loopbackFlag, portFlag8000, twoWorkers,
			},
			env:    nil,
			reload: []string{testPHP, artisan, octaneReload, "--server=swoole"},
		},
		{
			name: "octane frankenphp through php-cli", profile: octaneProfile(frankenPHP), options: cli,
			argv: []string{
				frankenPHPBin, phpCLI, artisan, octaneStart, frankenFlag, "--host=::1",
				"--port=9000", "--workers=4",
			},
			env:    nil,
			reload: []string{frankenPHPBin, phpCLI, artisan, octaneReload, frankenFlag},
		},
		{
			name: frankenPHPBin, profile: frankenPHPProfile(), options: cli,
			argv:   []string{frankenPHPBin, "php-server", "--listen", "[::1]:9000", "--root", publicDir},
			env:    nil,
			reload: nil,
		},
		{
			name: artisan, profile: artisanProfile(), options: local,
			argv:   []string{testPHP, artisan, "serve", loopbackFlag, portFlag8000},
			env:    nil,
			reload: nil,
		},
		{
			name:    string(devconfig.ServerCommand),
			profile: commandProfile(devconfig.Command{testPHP, "-S", "{host}:{port}", "-t", publicDir}, nil),
			options: local,
			argv:    []string{testPHP, "-S", "127.0.0.1:8000", "-t", publicDir},
			env:     []string{"PORT=8000"},
			reload:  nil,
		},
	}
}

func TestOctaneStartedWithRun(t *testing.T) {
	t.Parallel()

	run := devconfig.Command{
		testPHP, laravel.ArtisanFile, octaneStart, frankenFlag, "--host={host}", "--port={port}",
		twoWorkers, "--caddyfile=resources/frankenphp/Caddyfile", "--max-requests=1000000",
	}
	project := app{
		lock: octaneLock, config: octaneConfig, env: "OCTANE_SERVER=frankenphp", caddy: false,
		onPath: false, settings: settings(devconfig.ServerOctane, run, nil),
	}.project(t)

	profile, _, err := Detect(project, settings(devconfig.ServerOctane, run, nil), exec.LookPath)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}

	options := testOptions()
	want := []string{
		testPHP, laravel.ArtisanFile, octaneStart, frankenFlag, loopbackFlag, portFlag8000,
		twoWorkers, "--caddyfile=resources/frankenphp/Caddyfile", "--max-requests=1000000",
	}

	if got := profile.Argv(options); !slices.Equal(got, want) {
		t.Errorf("Argv = %q, want %q", got, want)
	}

	if got := profile.Env(options); !slices.Equal(got, []string{"PORT=8000"}) {
		t.Errorf("Env = %q, want PORT=8000", got)
	}

	if profile.Workers {
		t.Error("Workers = true, want false: serve.run says the workers")
	}

	reload := []string{testPHP, laravel.ArtisanFile, octaneReload, frankenFlag}
	if got := profile.Reload(options); !slices.Equal(got, reload) {
		t.Errorf("Reload = %q, want %q", got, reload)
	}

	octanePort := func(key string) string { return map[string]string{octanePortEnv: "9001"}[key] }
	if got := firstSet(profile.Lookup(octanePort), profile.PortEnv); got != "9001" {
		t.Errorf("port = %q, want OCTANE_PORT's 9001", got)
	}

	for kind, want := range map[watch.Kind]Reaction{watch.Code: Restart, watch.Env: Restart} {
		if got := profile.OnChange(kind); got != want {
			t.Errorf("kind %d reacts %s, want %s", kind, got, want)
		}
	}
}

func TestReactions(t *testing.T) {
	t.Parallel()

	reload := devconfig.Command{"kill", "-USR2", "1"}
	cases := []struct {
		name     string
		profile  Profile
		onChange devconfig.OnChange
		want     [3]Reaction
	}{
		{"octane swoole", octaneProfile(swoole), devconfig.OnChangeAuto, [3]Reaction{Reload, Restart, Restart}},
		{"octane roadrunner", octaneProfile(roadRunner), devconfig.OnChangeAuto, [3]Reaction{Reload, Restart, Restart}},
		{
			"octane frankenphp",
			octaneProfile(frankenPHP),
			devconfig.OnChangeAuto,
			[3]Reaction{Restart, Restart, Restart},
		},
		{
			"octane frankenphp reload",
			octaneProfile(frankenPHP),
			devconfig.OnChangeReload,
			[3]Reaction{Reload, Restart, Restart},
		},
		{
			"octane swoole restart",
			octaneProfile(swoole),
			devconfig.OnChangeRestart,
			[3]Reaction{Restart, Restart, Restart},
		},
		{"octane swoole none", octaneProfile(swoole), devconfig.OnChangeNone, [3]Reaction{Nothing, Restart, Restart}},
		{"frankenphp", frankenPHPProfile(), devconfig.OnChangeAuto, [3]Reaction{Nothing, Restart, Restart}},
		{"frankenphp restart", frankenPHPProfile(), devconfig.OnChangeRestart, [3]Reaction{Restart, Restart, Restart}},
		{"artisan", artisanProfile(), devconfig.OnChangeAuto, [3]Reaction{Nothing, Nothing, Nothing}},
		{"artisan restart", artisanProfile(), devconfig.OnChangeRestart, [3]Reaction{Restart, Nothing, Nothing}},
		{"command", commandProfile(reload, nil), devconfig.OnChangeAuto, [3]Reaction{Restart, Restart, Restart}},
		{"command none", commandProfile(reload, nil), devconfig.OnChangeNone, [3]Reaction{Nothing, Restart, Restart}},
		{
			"command reload",
			commandProfile(reload, reload),
			devconfig.OnChangeReload,
			[3]Reaction{Reload, Restart, Restart},
		},
		{"external", externalReloadProfile(reload), devconfig.OnChangeAuto, [3]Reaction{Reload, Reload, Reload}},
		{"external none", externalReloadProfile(reload), devconfig.OnChangeNone, [3]Reaction{Nothing, Reload, Reload}},
	}

	for _, test := range cases {
		profile, err := test.profile.WithOnChange(test.onChange)
		if err != nil {
			t.Errorf("%s: WithOnChange(%s): %v", test.name, test.onChange, err)

			continue
		}

		for nth, kind := range []watch.Kind{watch.Code, watch.Env, watch.Dependencies} {
			if got := profile.OnChange(kind); got != test.want[nth] {
				t.Errorf("%s: kind %d reacts %s, want %s", test.name, kind, got, test.want[nth])
			}
		}
	}
}

func TestWithOnChangeRejects(t *testing.T) {
	t.Parallel()

	cases := []struct {
		profile  Profile
		onChange devconfig.OnChange
		err      error
	}{
		{artisanProfile(), devconfig.OnChangeReload, errNoReload},
		{frankenPHPProfile(), devconfig.OnChangeReload, errNoReload},
		{commandProfile(devconfig.Command{trueCmd}, nil), devconfig.OnChangeReload, errNoReload},
		{externalReloadProfile(devconfig.Command{trueCmd}), devconfig.OnChangeRestart, errNoProcess},
		{artisanProfile(), devconfig.OnChange("sometimes"), errUnknownOnChange},
	}

	for _, test := range cases {
		_, err := test.profile.WithOnChange(test.onChange)
		if !errors.Is(err, test.err) {
			t.Errorf("%s with on_change %s: err = %v, want %v", test.profile.Name, test.onChange, err, test.err)
		}
	}
}

func testOptions() Options {
	return Options{Host: "127.0.0.1", Port: 8000, PHP: devconfig.Command{testPHP}, Workers: 2}
}
