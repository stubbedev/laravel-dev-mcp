package devconfig

import (
	"slices"
	"testing"
	"time"
)

func TestLoadLazyParts(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeConfig(t, root, FileName, `
idle: 90s
serve:
  lazy: true
ws:
  lazy: true
processes:
  webpack:
    run: npx webpack serve --port {port}
    port: 3000
    lazy: true
`)

	cfg, _, err := Load(root, "")
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Idle != Duration(90*time.Second) || !cfg.Serve.Lazy || !cfg.WS.Lazy {
		t.Errorf("idle, serve.lazy, ws.lazy = %v, %t, %t; want 1m30s, true, true",
			cfg.Idle, cfg.Serve.Lazy, cfg.WS.Lazy)
	}

	webpack := cfg.Processes["webpack"]
	if webpack.Port != 3000 || !webpack.Lazy {
		t.Errorf("webpack port, lazy = %d, %t; want 3000, true", webpack.Port, webpack.Lazy)
	}
}

func TestALazyProcessMayTakeItsPortFromAnEnvKey(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeConfig(t, root, FileName, "processes:\n  web:\n    run: x\n    port_env: WEB_PORT\n    lazy: true\n")

	cfg, _, err := Load(root, "")
	if err != nil {
		t.Fatal(err)
	}

	if web := cfg.Processes["web"]; web.PortEnv != "WEB_PORT" || !web.Listens() {
		t.Errorf("port_env, listens = %q, %t; want WEB_PORT, true", web.PortEnv, web.Listens())
	}
}

func TestDefaultsAreNotLazy(t *testing.T) {
	t.Parallel()

	cfg := Defaults()
	if cfg.Serve.Lazy || cfg.WS.Lazy {
		t.Errorf("serve.lazy, ws.lazy = %t, %t; want neither lazy", cfg.Serve.Lazy, cfg.WS.Lazy)
	}

	if cfg.Idle != Duration(defaultIdle) {
		t.Errorf("idle = %v, want %v", cfg.Idle, defaultIdle)
	}
}

func TestProcessExpandedReplacesHostAndPort(t *testing.T) {
	t.Parallel()

	process := Process{
		Run:     Command{"dev-server", "--bind", "{host}:{port}"},
		Watch:   false,
		Cwd:     "",
		Env:     map[string]string{"WEBPACK_DEV_SERVER_PORT": "{port}", "A": "x{host}"},
		Port:    3000,
		PortEnv: "",
		Lazy:    true,
		URL:     "",
	}

	run, env := process.Expanded("127.0.0.1", 41234)

	if want := (Command{"dev-server", "--bind", "127.0.0.1:41234"}); !slices.Equal(run, want) {
		t.Errorf("run = %q, want %q", run, want)
	}

	if want := []string{"A=x127.0.0.1", "WEBPACK_DEV_SERVER_PORT=41234"}; !slices.Equal(env, want) {
		t.Errorf("env = %q, want %q", env, want)
	}
}
