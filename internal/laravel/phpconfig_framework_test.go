package laravel_test

import (
	"errors"
	"io/fs"
	"maps"
	"reflect"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
)

const (
	queueConfigFile = "config/queue.php"
	databaseQueue   = "database"
	queueDefault    = "queue.default"
	failedJobsTable = "failed_jobs"
	failedTableKey  = "queue.failed.table"
	syncQueue       = "sync"
	createApp       = "<?php $app = Application::configure(basePath: dirname(__DIR__))->create()"
)

func syncConnection() map[string]any {
	return map[string]any{laravel.DriverKey: syncQueue}
}

func skeleton(t *testing.T, files laraveltest.Files) *laravel.Project {
	t.Helper()

	tree := laraveltest.FrameworkConfig(t, queueConfigName)
	maps.Copy(tree, files)

	return laraveltest.Project(t, tree)
}

func wantConfig(t *testing.T, proj *laravel.Project, want map[string]any) {
	t.Helper()

	for key, wantVal := range want {
		got, err := proj.Config(key)
		if err != nil || !got.Found || got.Lossy {
			t.Errorf("%s: found=%v lossy=%v err=%v", key, got.Found, got.Lossy, err)

			continue
		}

		if !reflect.DeepEqual(got.Value, wantVal) {
			t.Errorf("%s = %#v, want %#v", key, got.Value, wantVal)
		}
	}
}

func TestConfigSkeletonReadsFrameworkConfig(t *testing.T) {
	t.Parallel()

	proj := skeleton(t, laraveltest.Files{
		laravel.DotEnv:   "DB_CONNECTION=pgsql\n",
		"config/app.php": `<?php return ['name' => 'Acme'];`,
	})

	wantConfig(t, proj, map[string]any{
		queueDefault:                        databaseQueue,
		"queue.connections.database.driver": databaseQueue,
		"queue.connections.database.table":  "jobs",
		"queue.connections.redis.queue":     "default",
		"queue.failed.database":             "pgsql",
		failedTableKey:                      failedJobsTable,
	})

	files, err := proj.ConfigFiles()
	if err != nil || !reflect.DeepEqual(files, []string{"app", queueConfigName}) {
		t.Errorf("ConfigFiles() = %v, %v; want [app queue]", files, err)
	}
}

func TestConfigMergesAppOverFrameworkConfig(t *testing.T) {
	t.Parallel()

	proj := skeleton(t, laraveltest.Files{queueConfigFile: `<?php
return [
    'default' => 'custom',
    'connections' => [
        'custom' => ['driver' => 'redis', 'queue' => 'emails'],
        'database' => ['driver' => 'database', 'table' => 'app_jobs'],
    ],
    'batching' => ['table' => 'app_batches'],
];
`})

	wantConfig(t, proj, map[string]any{
		queueDefault:                        "custom",
		"queue.connections.custom.queue":    "emails",
		"queue.connections.redis.driver":    redisConnection,
		"queue.connections.sync":            syncConnection(),
		"queue.connections.database.driver": databaseQueue,
		"queue.connections.database.table":  "app_jobs",
		"queue.batching":                    map[string]any{laravel.TableKey: "app_batches"},
		failedTableKey:                      failedJobsTable,
	})

	got, err := proj.Config("queue.connections.database.retry_after")
	if err != nil || got.Found {
		t.Errorf("an app connection replaces the framework's whole: retry_after = %#v, %v", got.Value, err)
	}
}

func TestConfigUnmergeableAppOptionIsLossy(t *testing.T) {
	t.Parallel()

	proj := skeleton(t, laraveltest.Files{queueConfigFile: `<?php return ['connections' => 'none'];`})

	got, err := proj.Config("queue.connections")
	if err != nil || !got.Found || !got.Lossy || got.Value != "none" {
		t.Errorf("queue.connections = %#v found=%v lossy=%v err=%v; want the app value, lossy",
			got.Value, got.Found, got.Lossy, err)
	}
}

func TestConfigWithoutAnyFileIsNotExist(t *testing.T) {
	t.Parallel()

	proj := laraveltest.Project(t, laraveltest.Files{})

	_, err := proj.Config(queueDefault)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Config without config/queue.php or the framework's: err = %v, want fs.ErrNotExist", err)
	}

	_, err = proj.ConfigFiles()
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ConfigFiles without either config dir: err = %v, want fs.ErrNotExist", err)
	}
}

func TestConfigHonoursDontMergeFrameworkConfiguration(t *testing.T) {
	t.Parallel()

	calls := map[string]string{
		"chained":  createApp + "->dontMergeFrameworkConfiguration(); return $app;",
		"nullsafe": createApp + "; $app?->DontMergeFrameworkConfiguration(); return $app;",
	}

	for name, src := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			proj := skeleton(t, laraveltest.Files{
				laravel.BootstrapAppFile: src,
				"config/app.php":         `<?php return ['name' => 'Acme'];`,
			})

			_, err := proj.Config(queueDefault)
			if !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("queue.default without the framework merge: err = %v, want fs.ErrNotExist", err)
			}

			files, err := proj.ConfigFiles()
			if err != nil || !reflect.DeepEqual(files, []string{"app"}) {
				t.Errorf("ConfigFiles() = %v, %v; want [app]", files, err)
			}
		})
	}
}

func TestConfigDontMergeKeepsOnlyTheAppFile(t *testing.T) {
	t.Parallel()

	proj := skeleton(t, laraveltest.Files{
		laravel.BootstrapAppFile: `<?php return Application::configure(basePath: dirname(__DIR__))
    ->create()
    ->dontMergeFrameworkConfiguration();`,
		queueConfigFile: `<?php return ['default' => 'sync', 'connections' => ['sync' => ['driver' => 'sync']]];`,
	})

	wantConfig(t, proj, map[string]any{
		queueDefault:        "sync",
		"queue.connections": map[string]any{"sync": syncConnection()},
	})

	got, err := proj.Config("queue.failed")
	if err != nil || got.Found {
		t.Errorf("queue.failed = %#v, %v; want unset without the framework merge", got.Value, err)
	}
}

func TestConfigBootstrapWithoutDontMergeMerges(t *testing.T) {
	t.Parallel()

	proj := skeleton(t, laraveltest.Files{laravel.BootstrapAppFile: `<?php
return Application::configure(basePath: dirname(__DIR__))
    ->withRouting(web: __DIR__.'/../routes/web.php')
    ->create();
`})

	wantConfig(t, proj, map[string]any{queueDefault: databaseQueue})
}

func TestConfigPartlyParsedBootstrapMakesFrameworkValuesLossy(t *testing.T) {
	t.Parallel()

	proj := skeleton(t, laraveltest.Files{
		laravel.BootstrapAppFile: createApp + " |> keep(...); return $app;",
		queueConfigFile:          `<?php return ['default' => 'sync'];`,
	})

	got, err := proj.Config(queueDefault)
	if err != nil || !got.Found || !got.Lossy || got.Value != syncQueue {
		t.Errorf("queue.default = %#v found=%v lossy=%v err=%v; want sync, lossy",
			got.Value, got.Found, got.Lossy, err)
	}
}

func TestConfigReadsNestedConfigFiles(t *testing.T) {
	t.Parallel()

	proj := laraveltest.Project(t, laraveltest.Files{
		"config/services.php":          `<?php return ['mailgun' => ['domain' => 'mg'], 'foo' => 'old', 'bar' => 'scalar'];`,
		"config/services/foo.php":      `<?php return ['key' => 'new'];`,
		"config/services/bar/baz.php":  `<?php return 'deep';`,
		"config/services.extra.php":    `<?php return ['on' => true];`,
		"config/custom/a.php":          `<?php return ['b' => 'c'];`,
		"config/.hidden.php":           `<?php return ['x' => 1];`,
		"config/services/.local.php":   `<?php return 'hidden';`,
		"config/.git/services/foo.php": `<?php return 'hidden';`,
	})

	wantConfig(t, proj, map[string]any{
		"services.mailgun.domain": "mg",
		"services.foo":            map[string]any{"key": "new"},
		"services.bar":            map[string]any{"baz": "deep"},
		"services.extra.on":       true,
		"custom.a.b":              "c",
	})

	for _, key := range []string{"services.local", ".hidden.x"} {
		got, err := proj.Config(key)
		if got.Found {
			t.Errorf("%s = %#v, %v; want dot files skipped", key, got.Value, err)
		}
	}

	files, err := proj.ConfigFiles()
	want := []string{"custom.a", "services", "services.bar.baz", "services.extra", "services.foo"}

	if err != nil || !reflect.DeepEqual(files, want) {
		t.Errorf("ConfigFiles() = %v, %v; want %v", files, err, want)
	}
}

func TestConfigNestedFilesUnderMergedFile(t *testing.T) {
	t.Parallel()

	proj := skeleton(t, laraveltest.Files{
		queueConfigFile:                `<?php return ['default' => 'redis'];`,
		"config/queue/connections.php": `<?php return ['only' => ['driver' => 'sync']];`,
	})

	wantConfig(t, proj, map[string]any{
		queueDefault:        redisConnection,
		"queue.connections": map[string]any{"only": syncConnection()},
		failedTableKey:      failedJobsTable,
	})
}

func TestConfigFrameworkFileReplacesNestedFilesWithoutAppFile(t *testing.T) {
	t.Parallel()

	proj := skeleton(t, laraveltest.Files{"config/queue/extra.php": `<?php return ['on' => true];`})

	wantConfig(t, proj, map[string]any{queueDefault: databaseQueue})

	got, err := proj.Config("queue.extra")
	if err != nil || got.Found {
		t.Errorf("queue.extra = %#v, %v; want unset, as LoadConfiguration sets the framework file last", got.Value, err)
	}
}

func TestConfigIntegerKeysInMergedArraysAreLossy(t *testing.T) {
	t.Parallel()

	proj := skeleton(t, laraveltest.Files{
		queueConfigFile: `<?php return ['default' => 'sync', 'connections' => ['sync' => ['driver' => 'sync'], 7 => 'x']];`,
	})

	got, err := proj.Config("queue.connections")
	if err != nil || !got.Found || !got.Lossy {
		t.Errorf("queue.connections found=%v lossy=%v err=%v; want lossy, array_merge renumbers integer keys",
			got.Found, got.Lossy, err)
	}
}

func TestConfigLookupPathsFollowTheFrameworkMerge(t *testing.T) {
	t.Parallel()

	both := laravel.ConfigFilePaths(queueConfigName)
	cases := map[string]struct {
		files laraveltest.Files
		want  laravel.ConfigPaths
	}{
		"merged": {files: laraveltest.Files{}, want: both},
		"opted out": {
			files: laraveltest.Files{laravel.BootstrapAppFile: createApp + "->dontMergeFrameworkConfiguration();"},
			want:  laravel.ConfigPaths{App: both.App, Framework: "", Package: ""},
		},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := skeleton(t, testCase.files).ConfigLookupPaths(queueConfigName)
			if err != nil || got != testCase.want {
				t.Errorf("ConfigLookupPaths(queue) = %+v, %v; want %+v", got, err, testCase.want)
			}
		})
	}
}
