package ws

import (
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/serve"
)

const (
	reverbLock  = `{"packages": [{"name": "laravel/reverb", "version": "v1.4.0"}], "packages-dev": []}`
	plainLock   = `{"packages": [{"name": "laravel/framework", "version": "v12.0.0"}], "packages-dev": []}`
	testPHP     = "php"
	soketiStart = "start"
	soketiName  = "soketi"
)

func project(t *testing.T, lock string) *laravel.Project {
	t.Helper()

	return laraveltest.Project(t, laraveltest.Files{laravel.ComposerLockFile: lock})
}

type detectCase struct {
	name       string
	lock       string
	cfg        devconfig.WS
	options    Options
	want       Server
	wantReason string
}

func TestChooseServer(t *testing.T) {
	t.Parallel()

	for _, test := range detectCases() {
		choice, err := Choose(project(t, test.lock), test.cfg)
		if err != nil {
			t.Errorf("%s: %v", test.name, err)

			continue
		}

		got, err := choice.Server(test.options)
		if err != nil {
			t.Errorf("%s: %v", test.name, err)

			continue
		}

		if got.Name != test.want.Name || !slices.Equal(got.Argv, test.want.Argv) ||
			!slices.Equal(got.Env, test.want.Env) {
			t.Errorf("%s: server %+v, want %+v", test.name, got, test.want)
		}

		if choice.Reason != test.wantReason {
			t.Errorf("%s: reason %q, want %q", test.name, choice.Reason, test.wantReason)
		}
	}
}

func detectCases() []detectCase {
	options := Options{Host: "0.0.0.0", Port: 6001, PHP: devconfig.Command{testPHP}, Debug: false}
	debug := options
	debug.Debug = true
	reverbArgv := []string{testPHP, laravel.ArtisanFile, reverbStart, "--host=0.0.0.0", "--port=6001"}
	soketi := devconfig.Command{"/usr/bin/soketi", soketiStart, "--host={host}", "--port={port}"}

	return []detectCase{
		{
			name:       "reverb installed",
			lock:       reverbLock,
			cfg:        devconfig.WS{Run: nil, Lazy: false},
			options:    options,
			want:       Server{Name: reverb, Argv: reverbArgv, Env: nil},
			wantReason: "laravel/reverb in composer.lock",
		},
		{
			name:       "reverb with debug",
			lock:       reverbLock,
			cfg:        devconfig.WS{Run: nil, Lazy: false},
			options:    debug,
			want:       Server{Name: reverb, Argv: slices.Concat(reverbArgv, []string{debugFlag}), Env: nil},
			wantReason: "laravel/reverb in composer.lock",
		},
		{
			name:    "custom command wins over reverb",
			lock:    reverbLock,
			cfg:     devconfig.WS{Run: soketi, Lazy: false},
			options: options,
			want: Server{
				Name: soketiName,
				Argv: []string{"/usr/bin/soketi", soketiStart, "--host=0.0.0.0", "--port=6001"},
				Env:  []string{serve.PortVar + "=6001"},
			},
			wantReason: "ws.run in laraveld.yaml",
		},
	}
}

func TestChooseServerErrors(t *testing.T) {
	t.Parallel()

	custom := devconfig.WS{Run: devconfig.Command{soketiName, soketiStart}, Lazy: false}
	debug := Options{Host: "127.0.0.1", Port: DefaultPort, PHP: devconfig.Command{testPHP}, Debug: true}

	cases := []struct {
		name string
		lock string
		cfg  devconfig.WS
		want error
	}{
		{name: "reverb not installed", lock: plainLock, cfg: devconfig.WS{Run: nil, Lazy: false}, want: ErrNotFound},
		{name: "debug with a custom command", lock: reverbLock, cfg: custom, want: ErrNoDebug},
	}

	for _, test := range cases {
		choice, err := Choose(project(t, test.lock), test.cfg)
		if err == nil {
			_, err = choice.Server(debug)
		}

		if !errors.Is(err, test.want) {
			t.Errorf("%s: error %v, want %v", test.name, err, test.want)
		}
	}

	if ErrNotFound.Error() != "no websocket server found: install laravel/reverb or set ws.run" {
		t.Errorf("not-found message %q", ErrNotFound)
	}
}

func TestChooseListenKeys(t *testing.T) {
	t.Parallel()

	packageFile := filepath.ToSlash(laravel.VendorConfigFile(laravel.ReverbPackage, reverbConfigName))
	packageConfig := `<?php return ['servers' => ['reverb' => [` +
		`'host' => env('REVERB_SERVER_HOST', '0.0.0.0'), 'port' => env('REVERB_SERVER_PORT', 8080)]]];`
	soketi := devconfig.WS{Run: devconfig.Command{soketiName, soketiStart}, Lazy: false}

	cases := []struct {
		name     string
		files    laraveltest.Files
		cfg      devconfig.WS
		wantPort []string
		wantHost []string
	}{
		{
			name:     "only the package config",
			files:    laraveltest.Files{packageFile: packageConfig},
			cfg:      devconfig.WS{Run: nil, Lazy: false},
			wantPort: []string{PortKey, PortEnv},
			wantHost: []string{HostEnv},
		},
		{
			name:     "a published config",
			files:    laraveltest.Files{packageFile: packageConfig, filepath.ToSlash(ConfigFile()): packageConfig},
			cfg:      devconfig.WS{Run: nil, Lazy: false},
			wantPort: []string{PortKey, PortEnv},
			wantHost: []string{HostKey, HostEnv},
		},
		{
			name:     "a custom command",
			files:    laraveltest.Files{packageFile: packageConfig, filepath.ToSlash(ConfigFile()): packageConfig},
			cfg:      soketi,
			wantPort: []string{PortEnv},
			wantHost: []string{HostEnv},
		},
	}

	for _, test := range cases {
		files := laraveltest.Files{laravel.ComposerLockFile: reverbLock}
		maps.Copy(files, test.files)

		profile, err := Choose(laraveltest.Project(t, files), test.cfg)
		if err != nil || !slices.Equal(profile.PortEnv, test.wantPort) ||
			!slices.Equal(profile.HostEnv, test.wantHost) {
			t.Errorf("%s: port keys %q, host keys %q, %v; want %q and %q", test.name, profile.PortEnv,
				profile.HostEnv, err, test.wantPort, test.wantHost)
		}
	}
}
