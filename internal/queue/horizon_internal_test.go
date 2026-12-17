package queue

import (
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
)

const (
	horizonLock    = `{"packages": [{"name": "` + laravel.HorizonPackage + `", "version": "v5.30.0"}], "packages-dev": []}`
	horizonAppPHP  = `<?php return ['env' => env('APP_ENV', 'production')];`
	horizonStubPHP = `<?php return [
    'defaults' => [
        'supervisor-1' => [
            'connection' => 'redis',
            'queue' => ['default'],
            'balance' => 'auto',
            'autoScalingStrategy' => 'time',
            'maxProcesses' => 1,
            'maxTime' => 0,
            'maxJobs' => 0,
            'memory' => 128,
            'tries' => 1,
            'timeout' => 60,
            'nice' => 0,
        ],
    ],
    'environments' => [
        'production' => [
            'supervisor-1' => [
                'maxProcesses' => 10,
                'balanceMaxShift' => 1,
                'balanceCooldown' => 3,
            ],
        ],
        'local' => [
            'supervisor-1' => [
                'maxProcesses' => 3,
            ],
        ],
    ],
];`
	horizonSupervisor = "supervisor-1"
	horizonRedis      = "redis"
)

func horizonProject(t *testing.T, appEnv, horizonPHP string, extra laraveltest.Files) *laravel.Project {
	t.Helper()

	files := laraveltest.Files{
		laravel.ComposerLockFile: horizonLock,
		"config/app.php":         horizonAppPHP,
		laravel.DotEnv:           "APP_ENV=" + appEnv + "\n",
	}
	if horizonPHP != "" {
		files[HorizonConfigFile()] = horizonPHP
	}

	maps.Copy(files, extra)

	return laraveltest.Project(t, files)
}

func noQueueConfig() devconfig.Queue {
	return devconfig.Defaults().Queue
}

func stubGroup(maxProcesses int) devconfig.Group {
	group := devconfig.DefaultGroup()
	noMaxTime := devconfig.Seconds(0)
	group.Queues = []string{testQueue}
	group.Max = maxProcesses
	group.Memory = 128
	group.Tries = 1
	group.Timeout = devconfig.Seconds(time.Minute)
	group.MaxTime = &noMaxTime

	return group
}

func TestWithHorizonGroupsReadsTheStubForTheAppEnvironment(t *testing.T) {
	t.Parallel()

	cases := map[string]int{"local": 3, "production": 10, "staging": 1}

	for appEnv, maxProcesses := range cases {
		got, from, err := withHorizonGroups(horizonProject(t, appEnv, horizonStubPHP, nil), noQueueConfig())
		if err != nil {
			t.Fatalf("%s: %v", appEnv, err)
		}

		want := map[string]devconfig.Group{horizonSupervisor: stubGroup(maxProcesses)}
		if from != HorizonConfigFile() || got.Connection != horizonRedis || !reflect.DeepEqual(got.Groups, want) {
			t.Errorf("%s: groups %+v on %q from %q; want %+v on %s from %s", appEnv, got.Groups, got.Connection,
				from, want, horizonRedis, HorizonConfigFile())
		}
	}
}

func TestWithHorizonGroupsNamesTheFilesTheyCameFrom(t *testing.T) {
	t.Parallel()

	packageFile := laravel.VendorConfigFile(laravel.HorizonPackage, horizonConfigName)
	packageConfig := laraveltest.PackageConfig(t, laravel.HorizonPackage, horizonConfigName)

	cases := map[string]struct {
		horizonPHP string
		want       string
	}{
		"only the package config": {horizonPHP: "", want: packageFile},
		"published over the package config": {
			horizonPHP: horizonStubPHP, want: HorizonConfigFile() + ", " + packageFile,
		},
	}

	for name, test := range cases {
		got, from, err := withHorizonGroups(horizonProject(t, "local", test.horizonPHP, packageConfig), noQueueConfig())
		if err != nil || from != test.want || got.Groups[horizonSupervisor].Max != 3 {
			t.Errorf("%s: groups %+v from %q, %v; want %s with max 3 from %q", name, got.Groups, from, err,
				horizonSupervisor, test.want)
		}
	}
}

func TestWithHorizonGroupsKeepsWhatItDoesNotApplyTo(t *testing.T) {
	t.Parallel()

	explicit := noQueueConfig()
	explicit.Groups = map[string]devconfig.Group{"notify": devconfig.DefaultGroup()}

	cases := map[string]struct {
		project *laravel.Project
		cfg     devconfig.Queue
	}{
		"explicit groups": {project: horizonProject(t, "local", horizonStubPHP, nil), cfg: explicit},
		"no laravel/horizon": {
			project: horizonProject(t, "local", horizonStubPHP, laraveltest.Files{
				laravel.ComposerLockFile: `{"packages": [], "packages-dev": []}`,
			}),
			cfg: noQueueConfig(),
		},
		"no config/horizon.php": {project: horizonProject(t, "local", "", nil), cfg: noQueueConfig()},
		"no supervisor deployed": {
			project: horizonProject(t, "local",
				`<?php return ['defaults' => ['s' => ['connection' => 'redis', 'maxProcesses' => 0]]];`, nil),
			cfg: noQueueConfig(),
		},
	}

	for name, test := range cases {
		got, from, err := withHorizonGroups(test.project, test.cfg)
		if err != nil || from != "" || !reflect.DeepEqual(got, test.cfg) {
			t.Errorf("%s: %+v from %q, %v; want the configuration unchanged", name, got, from, err)
		}
	}
}

func TestWithHorizonGroupsMergesAsHorizonDoes(t *testing.T) {
	t.Parallel()

	project := horizonProject(t, "local", `<?php return [
    'defaults' => [
        'mail' => ['connection' => 'redis', 'queue' => ['mail', 'notifications'], 'max_processes' => 2],
        'idle' => ['connection' => 'redis', 'processes' => 0],
    ],
    'environments' => [
        'loc*' => [
            'mail' => ['queue' => ['high'], 'min_processes' => 1, 'tries' => 3, 'sleep' => 2],
            'media' => ['connection' => 'redis', 'queue' => 'transcode,thumbnails', 'timeout' => 3600,
                'memory' => 512, 'maxProcesses' => 4, 'balance' => 'simple'],
        ],
    ],
];`, nil)

	got, _, err := withHorizonGroups(project, noQueueConfig())
	if err != nil {
		t.Fatal(err)
	}

	mail := devconfig.DefaultGroup()
	mail.Queues, mail.Max, mail.Min, mail.Tries, mail.Sleep = []string{"high", "notifications"}, 2, 1, 3,
		devconfig.Seconds(2*time.Second)

	media := devconfig.DefaultGroup()
	media.Queues, media.Max, media.Memory, media.Timeout = []string{"transcode", "thumbnails"}, 4, 512,
		devconfig.Seconds(time.Hour)

	want := map[string]devconfig.Group{"mail": mail, "media": media}
	if !reflect.DeepEqual(got.Groups, want) {
		t.Errorf("groups = %+v, want %+v", got.Groups, want)
	}
}

func TestWithHorizonGroupsKeepsAnExplicitConnection(t *testing.T) {
	t.Parallel()

	cfg := noQueueConfig()
	cfg.Connection = "redis-long"

	got, _, err := withHorizonGroups(horizonProject(t, "local", horizonStubPHP, nil), cfg)
	if err != nil || got.Connection != cfg.Connection || len(got.Groups) != 1 {
		t.Errorf("connection %q, groups %v, %v; want %s and the stub's group", got.Connection, got.Groups, err,
			cfg.Connection)
	}
}

func TestWithHorizonGroupsRejectsWhatItCannotRun(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		horizonPHP string
		want       error
		names      []string
	}{
		"two connections": {
			horizonPHP: `<?php return ['defaults' => [
				'a' => ['connection' => 'redis'], 'b' => ['connection' => 'redis-long']]];`,
			want:  errHorizonConnections,
			names: []string{"redis, redis-long", devconfig.FileName},
		},
		"two environment patterns": {
			horizonPHP: `<?php return ['environments' => ['l*' => [], '*l' => []]];`,
			want:       errHorizonEnvironments,
			names:      []string{"*l, l*"},
		},
		"a non-integer": {
			horizonPHP: `<?php return ['defaults' => ['a' => ['connection' => 'redis', 'memory' => 'lots']]];`,
			want:       errHorizonNotInteger,
			names:      []string{`supervisor "a"`, horizonMemory},
		},
		"min above max": {
			horizonPHP: `<?php return ['defaults' => ['a' => ['minProcesses' => 3, 'maxProcesses' => 2]]];`,
			want:       nil,
			names:      []string{`supervisor "a"`, devconfig.PointerMin},
		},
	}

	for name, test := range cases {
		_, _, err := withHorizonGroups(horizonProject(t, "local", test.horizonPHP, nil), noQueueConfig())
		if err == nil || (test.want != nil && !errors.Is(err, test.want)) {
			t.Errorf("%s: %v, want %v", name, err, test.want)

			continue
		}

		for _, part := range append([]string{HorizonConfigFile()}, test.names...) {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("%s: error %q does not name %s", name, err, part)
			}
		}
	}
}

func TestDetectGroupsKeepsTheErrorForConfig(t *testing.T) {
	t.Parallel()

	project := horizonProject(t, "local", `<?php return ['defaults' => [
		'a' => ['connection' => 'redis'], 'b' => ['connection' => 'redis-long']]];`, nil)

	cfg, from, err := DetectGroups(project, noQueueConfig()).Config()
	if !errors.Is(err, errHorizonConnections) || from != "" || len(cfg.Groups) != 0 {
		t.Errorf("Config() = %+v, %q, %v; want no groups and %v", cfg, from, err, errHorizonConnections)
	}

	cfg, from, err = DetectGroups(horizonProject(t, "local", horizonStubPHP, nil), noQueueConfig()).Config()
	if err != nil || from != HorizonConfigFile() || !reflect.DeepEqual(cfg.Groups[horizonSupervisor], stubGroup(3)) {
		t.Errorf("Config() = %+v, %q, %v; want %s from %s", cfg, from, err, horizonSupervisor, HorizonConfigFile())
	}
}

func TestDetectGroupsReadsQueuesFrom(t *testing.T) {
	t.Parallel()

	project := laraveltest.Project(t, laraveltest.Files{"package.json": `{"queues": {"big": ["high", "low"]}}`})

	big := devconfig.DefaultGroup()
	big.QueuesFrom = "package.json#/queues/big"

	cfg := noQueueConfig()
	cfg.Groups = map[string]devconfig.Group{"big": big}

	detected, _, err := DetectGroups(project, cfg).Config()
	if err != nil || !slices.Equal(detected.Groups["big"].Queues, []string{"high", "low"}) {
		t.Fatalf("Config() = %+v, %v; want big on high, low", detected, err)
	}

	big.QueuesFrom = "package.json#/queues/small"
	cfg.Groups = map[string]devconfig.Group{"big": big}

	_, _, err = DetectGroups(project, cfg).Config()

	want := "/queue/groups/big/queues_from: package.json: /queues/small: no value"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Config() error = %v, want the missing pointer named", err)
	}
}
