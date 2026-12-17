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
)

func skeleton(t *testing.T, files laraveltest.Files) *laravel.Project {
	t.Helper()

	tree := laraveltest.FrameworkConfig(t, "queue")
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
		"queue.default":                     databaseQueue,
		"queue.connections.database.driver": databaseQueue,
		"queue.connections.database.table":  "jobs",
		"queue.connections.redis.queue":     "default",
		"queue.failed.database":             "pgsql",
		"queue.failed.table":                "failed_jobs",
	})

	files, err := proj.ConfigFiles()
	if err != nil || !reflect.DeepEqual(files, []string{"app", "queue"}) {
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
		"queue.default":                     "custom",
		"queue.connections.custom.queue":    "emails",
		"queue.connections.redis.driver":    "redis",
		"queue.connections.sync":            map[string]any{"driver": "sync"},
		"queue.connections.database.driver": databaseQueue,
		"queue.connections.database.table":  "app_jobs",
		"queue.batching":                    map[string]any{"table": "app_batches"},
		"queue.failed.table":                "failed_jobs",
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

	_, err := proj.Config("queue.default")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Config without config/queue.php or the framework's: err = %v, want fs.ErrNotExist", err)
	}

	_, err = proj.ConfigFiles()
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ConfigFiles without either config dir: err = %v, want fs.ErrNotExist", err)
	}
}
