package ws

import (
	"errors"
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

func TestDetect(t *testing.T) {
	t.Parallel()

	for _, test := range detectCases() {
		got, reason, err := Detect(project(t, test.lock), test.cfg, test.options)
		if err != nil {
			t.Errorf("%s: %v", test.name, err)

			continue
		}

		if got.Name != test.want.Name || !slices.Equal(got.Argv, test.want.Argv) ||
			!slices.Equal(got.Env, test.want.Env) {
			t.Errorf("%s: server %+v, want %+v", test.name, got, test.want)
		}

		if reason != test.wantReason {
			t.Errorf("%s: reason %q, want %q", test.name, reason, test.wantReason)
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
			cfg:        devconfig.WS{Run: nil},
			options:    options,
			want:       Server{Name: reverb, Argv: reverbArgv, Env: nil},
			wantReason: "laravel/reverb in composer.lock",
		},
		{
			name:       "reverb with debug",
			lock:       reverbLock,
			cfg:        devconfig.WS{Run: nil},
			options:    debug,
			want:       Server{Name: reverb, Argv: slices.Concat(reverbArgv, []string{debugFlag}), Env: nil},
			wantReason: "laravel/reverb in composer.lock",
		},
		{
			name:    "custom command wins over reverb",
			lock:    reverbLock,
			cfg:     devconfig.WS{Run: soketi},
			options: options,
			want: Server{
				Name: "soketi",
				Argv: []string{"/usr/bin/soketi", soketiStart, "--host=0.0.0.0", "--port=6001"},
				Env:  []string{serve.PortVar + "=6001"},
			},
			wantReason: "ws.run in laraveld.yaml",
		},
	}
}

func TestDetectErrors(t *testing.T) {
	t.Parallel()

	custom := devconfig.WS{Run: devconfig.Command{"soketi", soketiStart}}
	debug := Options{Host: "127.0.0.1", Port: DefaultPort, PHP: devconfig.Command{testPHP}, Debug: true}

	cases := []struct {
		name string
		lock string
		cfg  devconfig.WS
		want error
	}{
		{name: "reverb not installed", lock: plainLock, cfg: devconfig.WS{Run: nil}, want: ErrNotFound},
		{name: "debug with a custom command", lock: reverbLock, cfg: custom, want: ErrNoDebug},
	}

	for _, test := range cases {
		_, _, err := Detect(project(t, test.lock), test.cfg, debug)
		if !errors.Is(err, test.want) {
			t.Errorf("%s: error %v, want %v", test.name, err, test.want)
		}
	}

	if ErrNotFound.Error() != "no websocket server found: install laravel/reverb or set ws.run" {
		t.Errorf("not-found message %q", ErrNotFound)
	}
}
