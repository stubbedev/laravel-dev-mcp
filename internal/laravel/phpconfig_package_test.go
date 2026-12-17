package laravel_test

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
)

const (
	horizonConfigName = "horizon"
	queueConfigName   = "queue"
	redisConnection   = "redis"
	defaultQueue      = "default"
	emailsQueue       = "emails"
)

func horizonApp(t *testing.T, files laraveltest.Files) *laravel.Project {
	t.Helper()

	tree := laraveltest.PackageConfig(t, laravel.HorizonPackage, horizonConfigName)
	maps.Copy(tree, laraveltest.FrameworkConfig(t, queueConfigName))
	maps.Copy(tree, files)

	return laraveltest.Project(t, tree)
}

func TestConfigReadsAnInstalledPackagesUnpublishedConfig(t *testing.T) {
	t.Parallel()

	proj := horizonApp(t, laraveltest.Files{laravel.DotEnv: "APP_NAME=\"Acme Shop\"\n"})

	wantConfig(t, proj, map[string]any{
		"horizon.use":    defaultQueue,
		"horizon.prefix": "acme_shop_horizon:",
		"horizon.defaults.supervisor-1.connection":             redisConnection,
		"horizon.defaults.supervisor-1.queue":                  []any{defaultQueue},
		"horizon.environments.local.supervisor-1.maxProcesses": int64(3),
	})

	files, err := proj.ConfigFiles()
	if err != nil || !slices.Contains(files, horizonConfigName) {
		t.Errorf("ConfigFiles() = %v, %v; want it to list %s", files, err, horizonConfigName)
	}
}

func TestConfigMergesThePublishedConfigOverThePackagesAtTheTopLevelOnly(t *testing.T) {
	t.Parallel()

	proj := horizonApp(t, laraveltest.Files{
		laravel.ConfigFilePaths(horizonConfigName).App: `<?php return [
    'use' => 'redis',
    'defaults' => ['emails' => ['connection' => 'redis', 'queue' => ['emails']]],
];`,
		"config/horizon/waits.php": `<?php return ['redis:emails' => 30];`,
	})

	wantConfig(t, proj, map[string]any{
		"horizon.use":        redisConnection,
		"horizon.middleware": []any{"web"},
		"horizon.defaults": map[string]any{
			emailsQueue: map[string]any{laravel.ConnectionKey: redisConnection, laravel.QueueKey: []any{emailsQueue}},
		},
		"horizon.waits": map[string]any{"redis:emails": int64(30)},
		"horizon.environments.local.supervisor-1.maxProcesses": int64(3),
	})
}

func TestConfigMergesPackageConfigWithoutTheFrameworkMerge(t *testing.T) {
	t.Parallel()

	optOut := laraveltest.Files{laravel.BootstrapAppFile: createApp + "->dontMergeFrameworkConfiguration();"}

	proj := horizonApp(t, optOut)
	wantConfig(t, proj, map[string]any{"horizon.defaults.supervisor-1.connection": redisConnection})

	got, err := proj.ConfigLookupPaths(horizonConfigName)

	want := laravel.ConfigPaths{
		App:       laravel.ConfigFilePaths(horizonConfigName).App,
		Framework: "",
		Package:   laravel.VendorConfigFile(laravel.HorizonPackage, horizonConfigName),
	}
	if err != nil || got != want {
		t.Errorf("ConfigLookupPaths(horizon) = %+v, %v; want %+v", got, err, want)
	}

	files, err := proj.ConfigFiles()
	if err != nil || !reflect.DeepEqual(files, []string{horizonConfigName}) {
		t.Errorf("ConfigFiles() = %v, %v; want [horizon]", files, err)
	}
}

func TestConfigOfAPublishedConfigArrayMergeRejectsIsLossy(t *testing.T) {
	t.Parallel()

	proj := horizonApp(t, laraveltest.Files{
		laravel.ConfigFilePaths(horizonConfigName).App: `<?php return 'horizon';`,
	})

	got, err := proj.Config(horizonConfigName)
	if err != nil || !got.Found || !got.Lossy || got.Value != horizonConfigName {
		t.Errorf("horizon = %#v found=%v lossy=%v err=%v; want the app's value, lossy",
			got.Value, got.Found, got.Lossy, err)
	}
}

func TestConfigWithoutTheInstalledPackageReadsNoPackageConfig(t *testing.T) {
	t.Parallel()

	proj := laraveltest.Project(t, laraveltest.FrameworkConfig(t, queueConfigName))

	got, err := proj.Config(horizonConfigName)
	if err == nil || got.Found {
		t.Errorf("horizon found=%v err=%v; want a missing file", got.Found, err)
	}
}

func TestConfigSourcesAreTheLookupFilesThatExist(t *testing.T) {
	t.Parallel()

	appFile := laravel.ConfigFilePaths(horizonConfigName).App
	packageFile := laravel.VendorConfigFile(laravel.HorizonPackage, horizonConfigName)
	published := laraveltest.Files{appFile: `<?php return ['use' => 'redis'];`}

	cases := []struct {
		name string
		proj *laravel.Project
		cfg  string
		want []string
	}{
		{name: "unpublished", proj: horizonApp(t, nil), cfg: horizonConfigName, want: []string{packageFile}},
		{
			name: "published", proj: horizonApp(t, published), cfg: horizonConfigName,
			want: []string{appFile, packageFile},
		},
		{
			name: "framework", proj: horizonApp(t, nil), cfg: queueConfigName,
			want: []string{laravel.ConfigFilePaths(queueConfigName).Framework},
		},
		{
			name: "framework merge off",
			proj: horizonApp(t, laraveltest.Files{
				laravel.BootstrapAppFile: createApp + "->dontMergeFrameworkConfiguration();",
			}),
			cfg: queueConfigName, want: nil,
		},
		{
			name: "not installed", proj: laraveltest.Project(t, laraveltest.FrameworkConfig(t, queueConfigName)),
			cfg: horizonConfigName, want: nil,
		},
	}

	for _, testCase := range cases {
		got, err := testCase.proj.ConfigSources(testCase.cfg)
		if err != nil || !slices.Equal(got, testCase.want) {
			t.Errorf("%s: ConfigSources(%s) = %v, %v; want %v", testCase.name, testCase.cfg, got, err, testCase.want)
		}
	}
}
