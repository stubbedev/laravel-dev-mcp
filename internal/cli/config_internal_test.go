package cli

import (
	"encoding/json"
	"os"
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
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/ws"
)

const invalidConfig = "queue:\n  groups:\n    media:\n      min: 3\n      max: 2\n"

func appWithConfig(t *testing.T, content string) string {
	t.Helper()

	root := laraveltest.App(t, nil)
	testfs.Write(t, configFile(root), content)

	return root
}

func configFile(root string) string {
	return filepath.Join(root, devconfig.FileName)
}

func configOf(t *testing.T, root string) effectiveConfig {
	t.Helper()

	return configWith(t, root, nil)
}

func configWith(t *testing.T, root string, environ map[string]string) effectiveConfig {
	t.Helper()

	got := runWith(t, testHost(t, false, environ, new(fakeServer).serve), "-C", root, jsonArg, configName)
	if got.exit != exitOK {
		t.Fatalf("exit = %d, stderr = %s", got.exit, got.stderr)
	}

	var effective effectiveConfig

	err := json.Unmarshal([]byte(got.stdout), &effective)
	if err != nil {
		t.Fatalf("decode %s: %v", got.stdout, err)
	}

	return effective
}

func TestConfigPrintsDetectionAndFilesRead(t *testing.T) {
	t.Parallel()

	root := appWithConfig(t, "serve:\n  server: artisan\nws:\n  run: node ws.js --port {port}\n")
	path := configFile(root)

	effective := configOf(t, root)
	wantServePort, wantWSPort := serve.DefaultPort, ws.DefaultPort

	detected := effective.Serve
	if detected.Server != string(devconfig.ServerArtisan) ||
		!strings.Contains(detected.DetectedFrom, devconfig.FileName) ||
		detected.Workers != devconfig.Defaults().Serve.Workers ||
		detected.Port != wantServePort {
		t.Errorf("serve = %+v, want artisan from %s with the default workers on %d", detected, devconfig.FileName,
			wantServePort)
	}

	websockets := effective.WS
	if websockets.Server != "node" || !strings.Contains(websockets.DetectedFrom, devconfig.FileName) ||
		len(websockets.Run) != 4 || websockets.Port != wantWSPort {
		t.Errorf("ws = %+v, want node from ws.run on %d", websockets, wantWSPort)
	}

	if !slices.Equal(effective.Files, []string{path}) {
		t.Errorf("files = %q, want %q", effective.Files, path)
	}
}

func TestConfigShowsThePortsUpUses(t *testing.T) {
	t.Parallel()

	root := appWithConfig(t, "serve:\n  server: artisan\nws:\n  run: node ws.js --port {port}\n")
	publicPort, reverbPort := 9000, 6001

	cases := []struct {
		name    string
		environ map[string]string
		wsPort  int
	}{
		{name: "$PORT", environ: map[string]string{serve.PortVar: strconv.Itoa(publicPort)}, wsPort: ws.DefaultPort},
		{
			name:    "$PORT and the reverb port",
			environ: map[string]string{serve.PortVar: strconv.Itoa(publicPort), ws.PortEnv: strconv.Itoa(reverbPort)},
			wsPort:  reverbPort,
		},
	}

	for _, test := range cases {
		effective := configWith(t, root, test.environ)
		if effective.Serve.Port != publicPort || effective.WS.Port != test.wsPort {
			t.Errorf("%s: serve on %d, ws on %d; want serve on %d and ws on %d", test.name, effective.Serve.Port,
				effective.WS.Port, publicPort, test.wsPort)
		}
	}
}

func TestConfigShowsTheQueueGroupsOfHorizon(t *testing.T) {
	t.Parallel()

	horizon := laraveltest.Files{
		laravel.ComposerLockFile: `{"packages": [{"name": "` + laravel.HorizonPackage + `", "version": "v5.30.0"}]}`,
		queue.HorizonConfigFile(): `<?php return ['defaults' => ['supervisor-1' => ` +
			`['connection' => 'redis', 'queue' => ['default', 'mail'], 'maxProcesses' => 3]]];`,
	}

	derived := configOf(t, laraveltest.App(t, horizon))
	group, ok := derived.Queue.Groups["supervisor-1"]

	if !ok || derived.Queue.DetectedFrom != queue.HorizonConfigFile() || derived.Queue.Connection != "redis" ||
		group.Max != 3 || !slices.Equal(group.Queues, []string{"default", "mail"}) {
		t.Errorf("queue = %+v, want supervisor-1 on redis with max 3 from %s", derived.Queue, queue.HorizonConfigFile())
	}

	explicit := laraveltest.App(t, horizon)
	testfs.Write(t, configFile(explicit), "queue:\n  groups:\n    mail:\n      queues: [mail]\n")

	configured := configOf(t, explicit)
	if _, ok := configured.Queue.Groups["mail"]; !ok || len(configured.Queue.Groups) != 1 ||
		configured.Queue.DetectedFrom != "" {
		t.Errorf("queue = %+v, want only the mail group of %s", configured.Queue, devconfig.FileName)
	}
}

func TestConfigShowsTheQueuesOfQueuesFrom(t *testing.T) {
	t.Parallel()

	root := appWithConfig(t, "queue:\n  groups:\n    big:\n      queues_from: "+testQueuesFrom+"\n")

	missing := configOf(t, root)
	if !strings.Contains(missing.Queue.Error, "/queue/groups/big/queues_from: read "+testPackageJSON) {
		t.Errorf("queue error %q, want the unreadable queues_from named", missing.Queue.Error)
	}

	testfs.Write(t, filepath.Join(root, testPackageJSON), `{"queues": {"big": ["high", "low"]}}`)

	group := configOf(t, root).Queue.Groups["big"]
	if !slices.Equal(group.Queues, []string{"high", "low"}) || group.QueuesFrom != testQueuesFrom {
		t.Errorf("big = %+v, want high, low from %s", group, testQueuesFrom)
	}
}

func TestConfigReportsDetectionErrors(t *testing.T) {
	t.Parallel()

	root := laraveltest.App(t, nil)

	effective := configOf(t, root)

	if effective.WS.Error == "" || effective.Files == nil || len(effective.Files) != 0 {
		t.Errorf("ws error %q, files %q; want the missing websocket server and an empty list", effective.WS.Error,
			effective.Files)
	}
}

func TestConfigCheckExitCodes(t *testing.T) {
	t.Parallel()

	valid := appWithConfig(t, "serve:\n  workers: 3\n")
	invalid := appWithConfig(t, invalidConfig)
	path := configFile(invalid)
	none := laraveltest.App(t, nil)

	for root, want := range map[string]int{valid: exitOK, none: exitOK, invalid: exitUsage} {
		got := runFake(t, "-C", root, configName, "--"+checkFlag)
		if got.exit != want {
			t.Errorf("%s: exit = %d, want %d; stderr = %s", root, got.exit, want, got.stderr)
		}

		if got.stdout != "" {
			t.Errorf("%s: stdout = %q, want nothing", root, got.stdout)
		}
	}

	got := runFake(t, "-C", invalid, jsonArg, configName, "--"+checkFlag)
	for _, want := range []string{`"code":"invalid_config"`, path, "/queue/groups/media/min"} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("stderr %q does not contain %q", got.stderr, want)
		}
	}
}

func TestConfigSchemaIsTheCheckedInFile(t *testing.T) {
	t.Parallel()

	got := runFake(t, configName, "--"+schemaFlag)
	if got.exit != exitOK {
		t.Fatalf("exit = %d, stderr = %s", got.exit, got.stderr)
	}

	checkedIn, err := os.ReadFile(filepath.Join("..", "..", devconfig.SchemaFile))
	if err != nil {
		t.Fatal(err)
	}

	if got.stdout != string(checkedIn) {
		t.Errorf("--%s differs from %s", schemaFlag, devconfig.SchemaFile)
	}
}

func TestConfigCheckAndSchemaAreExclusive(t *testing.T) {
	t.Parallel()

	got := runFake(t, configName, "--"+checkFlag, "--"+schemaFlag)
	if got.exit != exitUsage {
		t.Errorf("exit = %d, want %d", got.exit, exitUsage)
	}
}

func TestInvalidConfigExitsUsage(t *testing.T) {
	t.Parallel()

	root := appWithConfig(t, invalidConfig)
	path := configFile(root)

	for _, command := range [][]string{{serveName}, {wsName}, {queueName}, {configName}} {
		got := runFake(t, append([]string{"-C", root}, command...)...)
		if got.exit != exitUsage || !strings.Contains(got.stderr, path) {
			t.Errorf("%v: exit = %d, stderr = %q; want %d naming %s", command, got.exit, got.stderr, exitUsage, path)
		}
	}
}
