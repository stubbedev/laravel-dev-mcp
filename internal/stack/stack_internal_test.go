package stack

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/ws"
)

const (
	octaneLock    = `{"packages": [{"name": "laravel/octane", "version": "v2.6.0"}], "packages-dev": []}`
	reverbLock    = `{"packages": [{"name": "laravel/reverb", "version": "v1.4.0"}], "packages-dev": []}`
	redisQueue    = `<?php return ['default' => 'redis', 'connections' => ['redis' => ['driver' => 'redis']]];`
	syncQueue     = `<?php return ['default' => 'sync', 'connections' => ['sync' => ['driver' => 'sync']]];`
	nullQueue     = `<?php return ['default' => 'null', 'connections' => []];`
	deferredQueue = `<?php return ['default' => 'later', 'connections' => ['later' => ['driver' => 'deferred']]];`
	forkedQueue   = `<?php return ['default' => 'forked', 'connections' => ['forked' => ['driver' => 'background']]];`
	rabbitQueue   = `<?php return ['default' => 'rabbit', 'connections' => ['rabbit' => ['driver' => 'rabbitmq']]];`
	failoverQueue = `<?php return ['default' => 'failover', 'connections' => [` +
		`'failover' => ['driver' => 'failover', 'connections' => ['redis', 'database', 'sync']], ` +
		`'redis' => ['driver' => 'redis'], 'database' => ['driver' => 'database'], 'sync' => ['driver' => 'sync']]];`
	missingQueue  = `<?php return ['default' => 'redis', 'connections' => []];`
	devPackage    = `{"scripts": {"dev": "vite", "build": "vite build"}}`
	buildPackage  = `{"scripts": {"build": "vite build"}}`
	testPartsList = "serve, queue:bulk, queue:mail, ws, horizon, vite"
	queueConfig   = "config/queue.php"
	mailGroup     = "mail"
	bulkGroup     = "bulk"
	horizonName   = "horizon"
	unknownName   = "nope"
	typoName      = "qeue"
)

func withGroups(names ...string) devconfig.Config {
	cfg := devconfig.Defaults()
	cfg.Queue.Groups = map[string]devconfig.Group{}

	for _, name := range names {
		cfg.Queue.Groups[name] = devconfig.DefaultGroup()
	}

	return cfg
}

func planApp(t *testing.T, files laraveltest.Files, cfg devconfig.Config, only, except []string) ([]Part, error) {
	t.Helper()

	project := laraveltest.Project(t, files)

	return Plan(project, cfg, queue.DetectGroups(project, cfg.Queue), only, except)
}

func withProcess(cfg devconfig.Config, name string, run ...string) devconfig.Config {
	cfg.Processes = map[string]devconfig.Process{
		name: {Run: run, Watch: true, Cwd: "", Env: nil, Port: 0, PortEnv: "", Lazy: false},
	}

	return cfg
}

type planCase struct {
	name   string
	files  laraveltest.Files
	cfg    devconfig.Config
	only   []string
	except []string
	want   []string
}

func detected(name string, files laraveltest.Files, cfg devconfig.Config, want ...string) planCase {
	return planCase{name: name, files: files, cfg: cfg, only: nil, except: nil, want: want}
}

func withWSRun(run ...string) devconfig.Config {
	cfg := devconfig.Defaults()
	cfg.WS.Run = run

	return cfg
}

func planCases() []planCase {
	defaults := devconfig.Defaults()
	full := laraveltest.Files{
		laravel.ComposerLockFile: reverbLock, queueConfig: redisQueue, packageJSON: devPackage, yarnLockfile: "",
	}
	fullConfig := withProcess(withGroups(mailGroup, bulkGroup), horizonName, "php", "artisan", horizonName)
	bulk, mail := QueuePartName(bulkGroup), QueuePartName(mailGroup)

	return []planCase{
		detected("bare app", laraveltest.Files{}, defaults, ServeName),
		detected("octane", laraveltest.Files{laravel.ComposerLockFile: octaneLock}, defaults, ServeName),
		detected("reverb", laraveltest.Files{laravel.ComposerLockFile: reverbLock}, defaults, ServeName, WSName),
		detected("ws.run without reverb", laraveltest.Files{}, withWSRun("soketi"), ServeName, WSName),
		detected("redis queue without groups", laraveltest.Files{queueConfig: redisQueue}, defaults,
			ServeName, QueuePartName(devconfig.DefaultGroupName)),
		detected("sync queue", laraveltest.Files{queueConfig: syncQueue}, withGroups(mailGroup), ServeName),
		detected("null queue", laraveltest.Files{queueConfig: nullQueue}, withGroups(mailGroup), ServeName),
		detected("deferred queue", laraveltest.Files{queueConfig: deferredQueue}, withGroups(mailGroup), ServeName),
		detected("background queue", laraveltest.Files{queueConfig: forkedQueue}, withGroups(mailGroup), ServeName),
		detected("rabbitmq queue without a probe", laraveltest.Files{queueConfig: rabbitQueue}, withGroups(mailGroup),
			ServeName, QueuePartName(mailGroup)),
		detected("dev script", laraveltest.Files{packageJSON: devPackage}, defaults, ServeName, ViteName),
		detected("no dev script", laraveltest.Files{packageJSON: buildPackage}, defaults, ServeName),
		detected("processes.vite replaces the dev script", laraveltest.Files{packageJSON: devPackage},
			withProcess(defaults, ViteName, "node", "dev.js"), ServeName, ViteName),
		detected("everything", full, fullConfig, ServeName, bulk, mail, WSName, horizonName, ViteName),
		{
			name: "only queue", files: full, cfg: fullConfig, only: []string{QueueName}, except: nil,
			want: []string{bulk, mail},
		},
		{
			name: "only one group", files: full, cfg: fullConfig, only: []string{mail, WSName}, except: nil,
			want: []string{mail, WSName},
		},
		{
			name: "except", files: full, cfg: fullConfig, only: nil, except: []string{ViteName, bulk},
			want: []string{ServeName, mail, WSName, horizonName},
		},
		{
			name: "only and except", files: full, cfg: fullConfig, only: []string{QueueName, ServeName},
			except: []string{bulk}, want: []string{ServeName, mail},
		},
	}
}

func TestPlan(t *testing.T) {
	t.Parallel()

	for _, test := range planCases() {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			parts, err := planApp(t, test.files, test.cfg, test.only, test.except)
			if err != nil {
				t.Fatal(err)
			}

			got := Names(parts)
			if !slices.Equal(got, test.want) {
				t.Fatalf("parts %q, want %q", got, test.want)
			}
		})
	}
}

func TestPlanCarriesTheChosenWebsocketServer(t *testing.T) {
	t.Parallel()

	cfg := withWSRun("/usr/bin/soketi", "start")
	project := laraveltest.Project(t, laraveltest.Files{})

	want, err := ws.Choose(project, cfg.WS)
	if err != nil {
		t.Fatal(err)
	}

	parts, err := Plan(project, cfg, queue.DetectGroups(project, cfg.Queue), []string{WSName}, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(parts) != 1 || parts[0].WS.Name != "soketi" || parts[0].WS.Reason != want.Reason {
		t.Fatalf("parts %+v, want the ws part with %s chosen because %s", parts, want.Name, want.Reason)
	}
}

func TestPlanDetails(t *testing.T) {
	t.Parallel()

	files := laraveltest.Files{queueConfig: redisQueue, packageJSON: devPackage, pnpmLockfile: ""}

	parts, err := planApp(t, files, withGroups(mailGroup), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	want := []Part{
		builtIn(ServeName, Serve),
		{Name: QueuePartName(mailGroup), Kind: Queue, Watch: true, Group: mailGroup, Process: noProcess(), WS: noWS()},
		processPart(ViteName, devconfig.Process{
			Run: devconfig.Command{
				"pnpm",
				"run",
				"dev",
			},
			Watch:   false,
			Cwd:     "",
			Env:     nil,
			Port:    0,
			PortEnv: "",
			Lazy:    false,
		}),
	}

	if !slices.EqualFunc(parts, want, func(a, b Part) bool {
		return a.Name == b.Name && a.Kind == b.Kind && a.Watch == b.Watch && a.Group == b.Group &&
			slices.Equal(a.Process.Run, b.Process.Run)
	}) {
		t.Fatalf("parts %+v, want %+v", parts, want)
	}
}

func TestOnlyServeInheritsThePort(t *testing.T) {
	t.Parallel()

	files := laraveltest.Files{
		laravel.ComposerLockFile: reverbLock, queueConfig: redisQueue, packageJSON: devPackage,
	}
	cfg := withProcess(withGroups(mailGroup), horizonName, "php", "artisan", horizonName)

	parts, err := planApp(t, files, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, part := range parts {
		if got := part.Inherits(serve.PortVar); got != (part.Kind == Serve) {
			t.Errorf("%s inherits $%s: %t", part.Name, serve.PortVar, got)
		}

		if !part.Inherits("PATH") {
			t.Errorf("%s does not inherit $PATH", part.Name)
		}
	}
}

func TestPlanRejectsUnknownNamesWithTheList(t *testing.T) {
	t.Parallel()

	files := laraveltest.Files{
		laravel.ComposerLockFile: reverbLock, queueConfig: redisQueue, packageJSON: devPackage,
	}
	cfg := withProcess(withGroups(mailGroup, bulkGroup), horizonName, "php", "artisan", horizonName)

	selections := [][2][]string{{{unknownName}, nil}, {nil, {QueuePartName(unknownName)}}, {{ServeName}, {typoName}}}
	for _, selection := range selections {
		_, err := planApp(t, files, cfg, selection[0], selection[1])
		if !errors.Is(err, ErrUnknownPart) {
			t.Fatalf("%q: %v, want ErrUnknownPart", selection, err)
		}

		want := "parts: " + testPartsList
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%q: %v does not list %q", selection, err, want)
		}
	}
}

func TestPlanRejectsAProcessNamedLikeABuiltIn(t *testing.T) {
	t.Parallel()

	redis := laraveltest.Files{queueConfig: redisQueue}
	sync := laraveltest.Files{queueConfig: syncQueue}
	reverb := laraveltest.Files{laravel.ComposerLockFile: reverbLock}
	bare, defaults, mail := laraveltest.Files{}, devconfig.Defaults(), withGroups(mailGroup)

	cases := []struct {
		name, process string
		files         laraveltest.Files
		cfg           devconfig.Config
	}{
		{name: "serve", process: ServeName, files: bare, cfg: defaults},
		{name: "queue with mapped groups", process: QueueName, files: redis, cfg: mail},
		{name: "queue with a sync connection", process: QueueName, files: sync, cfg: mail},
		{name: "a queue group", process: QueuePartName(bulkGroup), files: redis, cfg: mail},
		{name: "ws without a websocket server", process: WSName, files: bare, cfg: defaults},
		{name: "ws with reverb", process: WSName, files: reverb, cfg: defaults},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			parts, err := planApp(t, test.files, withProcess(test.cfg, test.process, "true"), nil, nil)
			if !errors.Is(err, errBuiltInName) || !strings.Contains(err.Error(), "processes."+test.process) {
				t.Fatalf("parts %q, %v; want processes.%s %v", Names(parts), err, test.process, errBuiltInName)
			}
		})
	}
}

func unknownPart(name string) string {
	return fmt.Sprintf("%s %q", ErrUnknownPart, name)
}

func unmappableHorizon() laraveltest.Files {
	return laraveltest.Files{
		laravel.ComposerLockFile: `{"packages": [{"name": "` + laravel.HorizonPackage + `", "version": "v5.30.0"}]}`,
		queue.HorizonConfigFile(): `<?php return ['defaults' => [
			'a' => ['connection' => 'redis'], 'b' => ['connection' => 'redis-long']]];`,
		queueConfig: redisQueue,
		packageJSON: devPackage,
	}
}

func TestPlanReportsEveryIndependentError(t *testing.T) {
	t.Parallel()

	broken := laraveltest.Files{laravel.ComposerLockFile: reverbLock, packageJSON: "{"}
	twoBuiltIns := withProcess(devconfig.Defaults(), ServeName, "php", "-S")
	soketi := withProcess(devconfig.Defaults(), WSName, "soketi")
	twoBuiltIns.Processes[WSName] = soketi.Processes[WSName]

	cases := []struct {
		name         string
		files        laraveltest.Files
		cfg          devconfig.Config
		only, except []string
		want         []string
	}{
		{
			name: "a process named queue and the Horizon error", files: unmappableHorizon(),
			cfg: withProcess(devconfig.Defaults(), QueueName, "php", "artisan", "queue:work"), only: nil, except: nil,
			want: []string{"processes.queue " + errBuiltInName.Error(), queue.HorizonConfigFile()},
		},
		{
			name: "two processes named like built-ins, a broken package.json and an unknown name", files: broken,
			cfg: twoBuiltIns, only: nil, except: []string{typoName},
			want: []string{
				"processes.serve " + errBuiltInName.Error(), "processes.ws " + errBuiltInName.Error(),
				"parse " + packageJSON, unknownPart(typoName),
			},
		},
		{
			name: "a process named like a built-in and an unknown name", files: laraveltest.Files{},
			cfg: withProcess(devconfig.Defaults(), ServeName, "php", "-S"), only: []string{unknownName}, except: nil,
			want: []string{"processes.serve " + errBuiltInName.Error(), unknownPart(unknownName)},
		},
		{
			name: "unknown names and the Horizon error", files: unmappableHorizon(), cfg: devconfig.Defaults(),
			only: []string{unknownName, QueuePartName(mailGroup)}, except: []string{typoName},
			want: []string{
				queue.HorizonConfigFile(), unknownPart(unknownName), unknownPart(QueuePartName(mailGroup)),
				unknownPart(typoName),
			},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			parts, err := planApp(t, test.files, test.cfg, test.only, test.except)
			if err == nil {
				t.Fatalf("parts %q, want errors %q", Names(parts), test.want)
			}

			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%v\ndoes not report %q", err, want)
				}
			}
		})
	}
}

func TestPlanRunsEachGroupOnEveryConnectionOfAFailoverConnection(t *testing.T) {
	t.Parallel()

	files := laraveltest.Files{queueConfig: failoverQueue}
	cfg := withGroups(mailGroup, bulkGroup)
	mailRedis, mailDatabase := QueuePartName(mailGroup)+":redis", QueuePartName(mailGroup)+":database"

	cases := []struct {
		only []string
		want []string
	}{
		{only: nil, want: []string{
			ServeName,
			QueuePartName(bulkGroup) + ":redis",
			QueuePartName(bulkGroup) + ":database",
			mailRedis,
			mailDatabase,
		}},
		{only: []string{QueuePartName(mailGroup)}, want: []string{mailRedis, mailDatabase}},
		{only: []string{mailDatabase}, want: []string{mailDatabase}},
	}

	for _, test := range cases {
		parts, err := planApp(t, files, cfg, test.only, nil)
		if err != nil || !slices.Equal(Names(parts), test.want) {
			t.Errorf("only %q: parts %q, %v; want %q", test.only, Names(parts), err, test.want)
		}

		for _, part := range parts {
			if part.Kind == Queue && !strings.HasPrefix(part.Name, QueuePartName(part.Group)+nameSeparator) {
				t.Errorf("part %s runs group %q", part.Name, part.Group)
			}
		}
	}
}

func TestPlanFailsOnAnUnconfiguredQueueConnectionOnlyWhenItRunsTheQueue(t *testing.T) {
	t.Parallel()

	files := laraveltest.Files{queueConfig: missingQueue}

	_, err := planApp(t, files, devconfig.Defaults(), nil, nil)
	if err == nil || !strings.Contains(err.Error(), `queue connection "redis" is not configured`) {
		t.Fatalf("Plan = %v, want the unconfigured connection reported", err)
	}

	parts, err := planApp(t, files, devconfig.Defaults(), nil, []string{QueueName})
	if err != nil || !slices.Equal(Names(parts), []string{ServeName}) {
		t.Fatalf("Plan except queue = %q, %v; want serve alone", Names(parts), err)
	}
}

func TestPlanAcceptsTheNameOfAPartDetectionFailedOn(t *testing.T) {
	t.Parallel()

	files := laraveltest.Files{laravel.ComposerLockFile: reverbLock, packageJSON: "{"}

	parts, err := planApp(t, files, devconfig.Defaults(), []string{ViteName, WSName}, nil)
	if err == nil || !strings.Contains(err.Error(), "parse "+packageJSON) {
		t.Fatalf("parts %q, %v; want the error parsing %s", Names(parts), err, packageJSON)
	}

	if errors.Is(err, ErrUnknownPart) {
		t.Fatalf("%v reports %s unknown although its detection failed", err, ViteName)
	}
}

func TestPlanFailsWithTheHorizonErrorOnlyWhenItRunsTheQueue(t *testing.T) {
	t.Parallel()

	files := unmappableHorizon()

	cases := []struct {
		only, except []string
		want         []string
	}{
		{only: nil, except: nil, want: nil},
		{only: []string{QueueName}, except: nil, want: nil},
		{only: []string{QueuePartName(mailGroup)}, except: nil, want: nil},
		{only: []string{ServeName}, except: []string{QueuePartName(mailGroup)}, want: nil},
		{only: nil, except: []string{QueueName}, want: []string{ServeName, ViteName}},
		{only: []string{ServeName, ViteName}, except: nil, want: []string{ServeName, ViteName}},
	}

	for _, test := range cases {
		parts, err := planApp(t, files, devconfig.Defaults(), test.only, test.except)

		switch {
		case test.want == nil && (err == nil || !strings.Contains(err.Error(), queue.HorizonConfigFile())):
			t.Errorf("only %q except %q: parts %q, %v; want the error of %s", test.only, test.except,
				Names(parts), err, queue.HorizonConfigFile())
		case test.want != nil && (err != nil || !slices.Equal(Names(parts), test.want)):
			t.Errorf("only %q except %q: parts %q, %v; want %q", test.only, test.except, Names(parts), err, test.want)
		default:
		}
	}
}

func TestNodePackageManager(t *testing.T) {
	t.Parallel()

	cases := []struct {
		files []string
		want  PackageManager
	}{
		{files: nil, want: NPM},
		{files: []string{"package-lock.json"}, want: NPM},
		{files: []string{pnpmLockfile}, want: PNPM},
		{files: []string{yarnLockfile}, want: Yarn},
		{files: []string{"bun.lock"}, want: Bun},
		{files: []string{"bun.lockb"}, want: Bun},
		{files: []string{yarnLockfile, pnpmLockfile}, want: PNPM},
	}

	for _, test := range cases {
		app := fstest.MapFS{}
		for _, name := range test.files {
			app[name] = &fstest.MapFile{Data: nil, Mode: 0, ModTime: time.Time{}, Sys: nil}
		}

		got := NodePackageManager(app)
		if got != test.want {
			t.Errorf("%q: %s, want %s", test.files, got, test.want)
		}
	}
}
