package devconfig

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/testfs"
)

const (
	mediaGroup = "media"

	issueExample = `
php: frankenphp php-cli
serve:
  server: octane
  workers: 4
  on_change: reload
queue:
  connection: redis
  groups:
    default:
      queues: [default, mail]
      max: 2
    media:
      queues:
        - transcode
      max: 4
      jobs_per_worker: 1
      memory: 512
      timeout: 1h
ws: {}
processes:
  vite:
    run: [npm, run, dev]
  scheduler:
    run: php artisan schedule:work
    watch: true
    env:
      A: b
`

	mergeBase = `
watch:
  include: [app, routes]
serve:
  workers: 3
  run: base-server
queue:
  groups:
    default:
      queues: [a, b]
      max: 2
      poll: 2s
`

	mergeEnv = `
watch:
  include: [app]
serve:
  workers: 5
queue:
  groups:
    default:
      max: 3
    media:
      max: 4
`

	mergeLocal = `
serve:
  run: [local-server, "--port={port}"]
queue:
  groups:
    default:
      queues: [c]
`
)

func writeConfig(t *testing.T, root, name, content string) string {
	t.Helper()

	path := filepath.Join(root, name)
	testfs.Write(t, path, content)

	return path
}

func envFileName(envName string) string {
	return envFileStem(envName) + fileExt
}

func TestLoadWithoutFileReturnsDefaults(t *testing.T) {
	t.Parallel()

	cfg, files, err := Load(t.TempDir(), "production")
	if err != nil {
		t.Fatal(err)
	}

	if files != nil {
		t.Errorf("files = %q, want none", files)
	}

	if !reflect.DeepEqual(cfg, Defaults()) {
		t.Errorf("Load = %+v, want Defaults %+v", cfg, Defaults())
	}
}

func TestLoadEmptyFileGivesDefaults(t *testing.T) {
	t.Parallel()

	for name, content := range map[string]string{"empty": "", "modeline only": Modeline + "\n"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			path := writeConfig(t, root, FileName, content)

			cfg, files, err := Load(root, "")
			if err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(files, []string{path}) {
				t.Errorf("files = %q, want %q", files, path)
			}

			if !reflect.DeepEqual(cfg, Defaults()) {
				t.Errorf("Load = %+v, want Defaults %+v", cfg, Defaults())
			}
		})
	}
}

func TestLoadIssueExample(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeConfig(t, root, FileName, Modeline+issueExample)

	cfg, _, err := Load(root, "")
	if err != nil {
		t.Fatal(err)
	}

	want := Defaults()
	want.PHP = Command{"frankenphp", "php-cli"}
	want.Serve.Server = ServerOctane
	want.Serve.Workers = 4
	want.Serve.OnChange = OnChangeReload
	want.Queue.Connection = "redis"

	defaultGroup := DefaultGroup()
	defaultGroup.Queues = []string{DefaultGroupName, "mail"}
	defaultGroup.Max = 2

	media := DefaultGroup()
	media.Queues = []string{"transcode"}
	media.Max = 4
	media.JobsPerWorker = 1
	media.Memory = 512
	media.Timeout = Seconds(time.Hour)

	want.Queue.Groups = map[string]Group{DefaultGroupName: defaultGroup, mediaGroup: media}
	want.Processes = map[string]Process{
		"vite": {
			Run:     Command{"npm", "run", "dev"},
			Watch:   false,
			Cwd:     "",
			Env:     nil,
			Port:    0,
			PortEnv: "",
			Lazy:    false,
			URL:     "",
		},
		"scheduler": {
			Run:     Command{"php", "artisan", "schedule:work"},
			Watch:   true,
			Cwd:     "",
			Env:     map[string]string{"A": "b"},
			Port:    0,
			PortEnv: "",
			Lazy:    false,
			URL:     "",
		},
	}

	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("Load =\n%+v\nwant\n%+v", cfg, want)
	}
}

func TestLoadResolvesScalarsAsTheSchemaExpects(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeConfig(t, root, FileName, `
queue:
  wake: false
  groups:
    default:
      queues: [on, off, yes, no, 5s]
      poll: 5s
      memory: 0x200
      max: 1e1
      verbose: true
processes:
  a:
    run: "true"
    env:
      ON: on
      PORT: "8080"
`)

	cfg, _, err := Load(root, "")
	if err != nil {
		t.Fatal(err)
	}

	group := cfg.Queue.Groups[DefaultGroupName]
	if want := []string{"on", "off", "yes", "no", "5s"}; !slices.Equal(group.Queues, want) {
		t.Errorf("queues = %q, want %q", group.Queues, want)
	}

	if group.Poll != Duration(5*time.Second) || group.Memory != 512 || group.Max != 10 {
		t.Errorf("poll, memory, max = %v, %d, %d; want 5s, 512, 10", group.Poll, group.Memory, group.Max)
	}

	if cfg.Queue.Wake {
		t.Error("queue.wake = true, want false")
	}

	if !group.Verbose {
		t.Error("verbose = false, want true")
	}

	if want := map[string]string{"ON": "on", "PORT": "8080"}; !reflect.DeepEqual(cfg.Processes["a"].Env, want) {
		t.Errorf("env = %q, want %q", cfg.Processes["a"].Env, want)
	}
}

func TestLoadMergeOrder(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	base := writeConfig(t, root, FileName, mergeBase)
	env := writeConfig(t, root, envFileName("staging"), mergeEnv)
	local := writeConfig(t, root, envFileName(localEnv), mergeLocal)
	writeConfig(t, root, envFileName("production"), "serve:\n  workers: 99\n")

	cfg, files, err := Load(root, "staging")
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{base, env, local}; !slices.Equal(files, want) {
		t.Errorf("files = %q, want %q", files, want)
	}

	if want := []string{"app"}; !slices.Equal(cfg.Watch.Include, want) {
		t.Errorf("watch.include = %q, want %q: arrays replace", cfg.Watch.Include, want)
	}

	if !slices.Equal(cfg.Watch.Exclude, Defaults().Watch.Exclude) {
		t.Errorf("watch.exclude = %q, want the default", cfg.Watch.Exclude)
	}

	if cfg.Serve.Workers != 5 {
		t.Errorf("serve.workers = %d, want 5 from the env file", cfg.Serve.Workers)
	}

	if want := (Command{"local-server", "--port={port}"}); !slices.Equal(cfg.Serve.Run, want) {
		t.Errorf("serve.run = %q, want %q from the local file", cfg.Serve.Run, want)
	}

	wantDefault := DefaultGroup()
	wantDefault.Queues = []string{"c"}
	wantDefault.Max = 3
	wantDefault.Poll = Duration(2 * time.Second)

	wantMedia := DefaultGroup()
	wantMedia.Max = 4

	want := map[string]Group{DefaultGroupName: wantDefault, mediaGroup: wantMedia}
	if !reflect.DeepEqual(cfg.Queue.Groups, want) {
		t.Errorf("queue.groups = %+v, want %+v", cfg.Queue.Groups, want)
	}
}

func TestLoadLocalEnvReadsLocalFileOnce(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	local := writeConfig(t, root, envFileName(localEnv), "serve:\n  workers: 7\n")

	cfg, files, err := Load(root, localEnv)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(files, []string{local}) {
		t.Errorf("files = %q, want only %q", files, local)
	}

	if cfg.Serve.Workers != 7 {
		t.Errorf("serve.workers = %d, want 7", cfg.Serve.Workers)
	}
}

func TestLoadRejectsEnvWithPathSeparator(t *testing.T) {
	t.Parallel()

	_, _, err := Load(t.TempDir(), "../x")
	if !errors.Is(err, ErrInvalidEnv) {
		t.Errorf("got %v, want %v", err, ErrInvalidEnv)
	}
}

func TestLoadRefusesMisnamedFiles(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		envName string
		want    string
	}{
		fileStem + ".yml":                      {envName: "", want: FileName},
		fileStem + ".json":                     {envName: "", want: FileName},
		envFileStem("staging") + ".yml":        {envName: "staging", want: envFileName("staging")},
		envFileStem(localEnv) + ".json":        {envName: "", want: envFileName(localEnv)},
		envFileStem("production") + ".unknown": {envName: "production", want: ""},
	}

	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			writeConfig(t, root, FileName, "serve:\n  workers: 2\n")
			misnamed := writeConfig(t, root, name, "serve:\n  workers: 3\n")

			cfg, _, err := Load(root, test.envName)
			if test.want == "" {
				if err != nil || cfg.Serve.Workers != 2 {
					t.Fatalf("Load = %d, %v; want the file %s ignored", cfg.Serve.Workers, err, name)
				}

				return
			}

			cfgErr, ok := errors.AsType[*Error](err)
			if !ok || cfgErr.File != misnamed || !errors.Is(err, errMisnamed) {
				t.Fatalf("got %v, want a misnamed-file error at %s", err, misnamed)
			}

			if !strings.Contains(err.Error(), "rename it to "+test.want) {
				t.Errorf("error %q does not name the rename to %s", err, test.want)
			}
		})
	}
}

type invalidFile struct {
	name    string
	content string
	pointer string
	message []string
}

func invalid(name, content, pointer string, message ...string) invalidFile {
	return invalidFile{name: name, content: content, pointer: pointer, message: message}
}

func invalidGroup(name, key, value string, message ...string) invalidFile {
	content := "queue:\n  groups:\n    " + DefaultGroupName + ":\n      " + key + ": " + value + "\n"

	return invalid(name, content, groupsPointer+"/"+DefaultGroupName+"/"+key, message...)
}

func invalidKeys() []invalidFile {
	return []invalidFile{
		invalid("unknown top-level key", "serv: {}\n", "/serv",
			`unknown key "serv"`, "valid keys: $schema, idle, open, php, processes, queue, serve, watch, ws"),
		invalid("unknown nested key", "serve:\n  workers: 2\n  servr: octane\n", "/serve/servr",
			`unknown key "servr"`, "valid keys: lazy, on_change, reload, run, server, workers"),
		invalid("unknown key in a queue group", "queue:\n  groups:\n    media:\n      maxx: 1\n",
			"/queue/groups/media/maxx", `unknown key "maxx"`, "jobs_per_worker"),
		invalid(
			"unknown key in a process",
			"processes:\n  a/b:\n    run: x\n    restart: true\n",
			"/processes/a~1b/restart",
			`unknown key "restart"`,
			"valid keys: cwd, env, lazy, port, port_env, run, url, watch",
		),
		invalid("missing required key", "processes:\n  vite:\n    watch: true\n", "/processes/vite", "run"),
		invalid("not an object", "[]\n", "", `want "object"`),
		invalid("a null document", "---\n", "", `got null, want "object"`),
		invalid("syntax error", "serve:\n  workers: [2\n", "", "yaml: line"),
	}
}

func invalidValues() []invalidFile {
	return []invalidFile{
		invalid("wrong type", "serve:\n  workers: two\n", "/serve/workers", `got the string "two", want "integer"`),
		invalid("on is a string", "queue:\n  wake: on\n", "/queue/wake", `want "boolean"`),
		invalid("wrong type of an object", "queue:\n  groups:\n    default: []\n", "/queue/groups/default",
			`want "object"`),
		invalid("wrong type in an array", "watch:\n  include: [app, 3]\n", "/watch/include/1", `want "string"`),
		invalid("enum", "serve:\n  server: octan\n", "/serve/server",
			`unknown value "octan"`, "valid values: auto, octane, artisan, frankenphp, command"),
		invalid("unterminated quote in a command", "processes:\n  vite:\n    run: npm run 'dev\n",
			"/processes/vite/run", errUnterminatedQuote.Error()),
		invalid("empty command array", "ws:\n  run: []\n", "/ws/run",
			errTooFewItems.Error()+": got 0, want at least 1"),
		invalid("null list", "watch:\n  include: null\n", "/watch/include", `got null, want "array"`),
		invalid("null command", "ws:\n  run: null\n", "/ws/run", `got null, want "string" or "array"`),
		invalid("empty value is null", "watch:\n  include:\n", "/watch/include", `got null, want "array"`),
		invalid("serve workers below 1", "serve:\n  workers: 0\n", "/serve/workers",
			"0 "+errBelowMinimum.Error()+" 1"),
		invalid(
			"process port above the maximum",
			"processes:\n  a:\n    run: x\n    port: 65536\n",
			"/processes/a/port",
			"65536 "+errAboveMaximum.Error()+" 65535",
		),
		invalid("process port 0", "processes:\n  a:\n    run: x\n    port: 0\n", "/processes/a/port",
			"0 "+errBelowMinimum.Error()+" 1"),
		invalid("lazy process without a port", "processes:\n  a:\n    run: x\n    lazy: true\n", "/processes/a/port",
			errLazyWithoutPort.Error()),
		invalid("zero idle", "idle: 0s\n", idlePointer, errNotPositive.Error()),
		invalid("serve.run with artisan", "serve:\n  server: artisan\n  run: [php, -S, \"{host}:{port}\"]\n",
			"/serve/run", errRunWithServer.Error(), "not artisan"),
		invalid("serve.run with frankenphp", "serve:\n  server: frankenphp\n  run: frankenphp run\n", "/serve/run",
			errRunWithServer.Error(), "not frankenphp"),
		invalid("url without a port", "processes:\n  a:\n    run: x\n    url: https://app.test:{port}/\n",
			"/processes/a/port", errURLWithoutPort.Error()),
		invalid("placeholder without a port", "processes:\n  a:\n    run: x\n    env:\n      P: \"{port}\"\n",
			"/processes/a/port", errPlaceholderWithoutPort.Error()),
		invalid("an infinite number", "serve:\n  workers: .inf\n", "/serve/workers", errNotFinite.Error()),
	}
}

func invalidGroups() []invalidFile {
	return []invalidFile{
		invalidGroup("bad duration", "poll", "5 seconds", "duration"),
		invalidGroup("negative duration", "sleep", "-1s", errNegativeDuration.Error()),
		invalidGroup("null queue list", "queues", "~", `got null, want "array"`),
		invalidGroup("null max_time", "max_time", "null", `got null, want "string"`),
		invalidGroup("verbose not a boolean", "verbose", "loud", `want "boolean"`),
		invalidGroup("group max below 1", "max", "0", "0 "+errBelowMinimum.Error()+" 1"),
		invalidGroup("negative tries", "tries", "-1", "-1 "+errBelowMinimum.Error()+" 0"),
		invalidGroup("min above the default max", "min", "2", errMinAboveMax.Error()),
		invalidGroup("zero poll", "poll", "0s", errNotPositive.Error()),
		invalidGroup("fractional timeout", "timeout", "1500ms", errFractionalSeconds.Error()),
		invalidGroup("fractional max_time", "max_time", "1.5s", errFractionalSeconds.Error()),
		invalidGroup("queue name with the separator", "queues", `["a,b"]`, `"a,b"`, errQueueName.Error()),
		invalidGroup("empty queue name", "queues", `[a, ""]`, `""`, errQueueName.Error()),
		invalid("min above max", "queue:\n  groups:\n    a~b:\n      min: 3\n      max: 2\n",
			"/queue/groups/a~0b/min", "3: "+errMinAboveMax.Error()+" 2"),
	}
}

func refusedYAML() []invalidFile {
	return []invalidFile{
		invalid("an anchor", "watch:\n  include: &dirs [app]\n", "/watch/include", errAnchor.Error()),
		invalid("an alias", "a: &x 1\nserve:\n  workers: *x\n", "/a", errAnchor.Error()),
		invalid("a merge key", "serve:\n  <<: {workers: 2}\n", "/serve", errKeyNotString.Error(), "!!merge"),
		invalid("an integer key", "processes:\n  1:\n    run: x\n", "/processes", errKeyNotString.Error(), "!!int"),
		invalid("a boolean key", "serve:\n  true: 1\n", "/serve", errKeyNotString.Error(), "!!bool"),
		invalid("a sequence key", "? [a]\n: 1\n", "", errKeyNotString.Error()),
		invalid("a duplicate key", "serve:\n  workers: 2\n  workers: 3\n", "/serve/workers", errDuplicateKey.Error()),
		invalid("multiple documents", "serve: {}\n---\nws: {}\n", "", errMultipleDocuments.Error()),
		invalid("a local tag", "serve:\n  server: !env SERVER\n", "/serve/server", errUnsupportedTag.Error(), "!env"),
		invalid("a timestamp", "queue:\n  connection: 2024-01-01\n", "/queue/connection",
			errUnsupportedTag.Error(), "!!timestamp", "quote"),
		invalid("a binary", "queue:\n  connection: !!binary aGk=\n", "/queue/connection", "!!binary"),
		invalid("a set", "watch:\n  include: !!set {app}\n", "/watch/include", "!!set"),
	}
}

func TestLoadInvalidFileNamesFileAndPointer(t *testing.T) {
	t.Parallel()

	for _, test := range slices.Concat(invalidKeys(), invalidValues(), invalidGroups(), refusedYAML()) {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			path := writeConfig(t, root, FileName, test.content)

			_, _, err := Load(root, "")

			cfgErr, ok := errors.AsType[*Error](err)
			if !ok {
				t.Fatalf("got %v, want a *Error", err)
			}

			if cfgErr.File != path || cfgErr.Pointer != test.pointer {
				t.Errorf("at %s %q, want %s %q", cfgErr.File, cfgErr.Pointer, path, test.pointer)
			}

			text := err.Error()
			for _, want := range append([]string{path}, test.message...) {
				if !strings.Contains(text, want) {
					t.Errorf("error %q does not contain %q", text, want)
				}
			}
		})
	}
}

func TestLoadErrorsCarryLineAndColumn(t *testing.T) {
	t.Parallel()

	cases := []struct {
		invalidFile

		line, column int
	}{
		{invalid("unknown key", "queue:\n  groups:\n    media:\n      maxx: 1\n", "/queue/groups/media/maxx"), 4, 7},
		{invalid("wrong type", "\nserve:\n  workers: two\n", "/serve/workers"), 3, 3},
		{invalid("array item", "watch:\n  include: [app, 3]\n", "/watch/include/1"), 2, 18},
		{invalid("whole document", "[]\n", ""), 1, 1},
		{invalid("alias", "a: &x 1\nserve:\n  workers: *x\n", "/a"), 1, 4},
		{invalid("non-string key", "processes:\n  x:\n    run: y\n  1:\n    run: x\n", "/processes"), 4, 3},
		{invalid("duplicate key", "serve:\n  workers: 2\n  workers: 3\n", "/serve/workers"), 3, 3},
		{invalid("second document", "serve: {}\n---\nws: {}\n", ""), 2, 1},
		{
			invalid("min above max", "queue:\n  groups:\n    a:\n      min: 3\n      max: 2\n", "/queue/groups/a/min"),
			4,
			7,
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			path := writeConfig(t, root, FileName, test.content)

			_, _, err := Load(root, "")

			cfgErr, ok := errors.AsType[*Error](err)
			if !ok || cfgErr.Pointer != test.pointer || cfgErr.Line != test.line || cfgErr.Column != test.column {
				t.Fatalf("got %v, want an error at %s, line %d, column %d", err, test.pointer, test.line, test.column)
			}

			want := path + ":" + strconv.Itoa(test.line) + ":" + strconv.Itoa(test.column) + ": "
			if test.pointer != "" {
				want += test.pointer + ": "
			}

			if !strings.HasPrefix(err.Error(), want) {
				t.Errorf("error %q does not start with %q", err, want)
			}
		})
	}
}

func TestLoadSyntaxErrorKeepsTheParsersLine(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := writeConfig(t, root, FileName, "serve:\n  workers: 2\n  server: \"octane\n")

	_, _, err := Load(root, "")

	cfgErr, ok := errors.AsType[*Error](err)
	if !ok || cfgErr.File != path || cfgErr.Line != 0 || !strings.Contains(err.Error(), "yaml: line 3") {
		t.Errorf("got %v, want the YAML parser's error naming line 3 of %s", err, path)
	}
}

func TestLoadNamesTheOverlayThatIsInvalid(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeConfig(t, root, FileName, "serve:\n  workers: 2\n")
	local := writeConfig(t, root, envFileName(localEnv), "serve:\n  wrokers: 2\n")

	_, _, err := Load(root, "")

	cfgErr, ok := errors.AsType[*Error](err)
	if !ok || cfgErr.File != local || cfgErr.Pointer != "/serve/wrokers" || cfgErr.Line != 2 {
		t.Errorf("got %v, want an error at %s:2 /serve/wrokers", err, local)
	}
}

func TestLoadNamesTheOverlayThatPutsMinAboveMax(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeConfig(t, root, FileName, "queue:\n  groups:\n    default:\n      min: 2\n      max: 3\n")
	env := writeConfig(t, root, envFileName("staging"), "queue:\n  groups:\n    default:\n      max: 1\n")

	_, _, err := Load(root, "staging")

	cfgErr, ok := errors.AsType[*Error](err)
	if !ok || cfgErr.File != env || cfgErr.Pointer != "/queue/groups/default/min" || cfgErr.Line != 0 {
		t.Errorf("got %v, want an error at %s /queue/groups/default/min without a line of that file", err, env)
	}
}

func TestGroupValidate(t *testing.T) {
	t.Parallel()

	jobs := DefaultGroup()
	jobs.JobsPerWorker = 0

	minAboveMax := DefaultGroup()
	minAboveMax.Min = 2

	fractional := DefaultGroup()
	fractional.Sleep = Seconds(1500 * time.Millisecond)

	separator := DefaultGroup()
	separator.Queues = []string{"a" + QueueSeparator + "b"}

	cases := map[string]struct {
		group   Group
		pointer string
	}{
		DefaultGroupName:       {group: DefaultGroup(), pointer: ""},
		"jobs_per_worker of 0": {group: jobs, pointer: "/jobs_per_worker"},
		"min above max":        {group: minAboveMax, pointer: PointerMin},
		"fractional sleep":     {group: fractional, pointer: "/sleep"},
		"queue separator":      {group: separator, pointer: PointerQueues},
	}

	for name, test := range cases {
		err := test.group.Validate()
		if test.pointer == "" {
			if err != nil {
				t.Errorf("%s: Validate = %v, want nil", name, err)
			}

			continue
		}

		cfgErr, ok := errors.AsType[*Error](err)
		if !ok || cfgErr.Pointer != test.pointer || cfgErr.File != "" {
			t.Errorf("%s: Validate = %v, want an error at %s", name, err, test.pointer)
		}

		if !strings.HasPrefix(err.Error(), test.pointer+": ") {
			t.Errorf("%s: error %q does not start with its pointer", name, err)
		}
	}
}

func TestDurationShortestForm(t *testing.T) {
	t.Parallel()

	cases := map[time.Duration]string{
		0:                                   "0s",
		10 * time.Second:                    "10s",
		time.Minute:                         "1m",
		10 * time.Minute:                    "10m",
		time.Hour:                           "1h",
		time.Hour + 30*time.Minute:          "1h30m",
		time.Hour + 30*time.Second:          "1h0m30s",
		time.Minute + 1500*time.Millisecond: "1m1.5s",
	}

	for duration, want := range cases {
		got := Duration(duration).String()
		if got != want {
			t.Errorf("Duration(%v).String() = %q, want %q", duration, got, want)
		}

		parsed, err := time.ParseDuration(got)
		if err != nil || parsed != duration {
			t.Errorf("%q parses to %v, %v; want %v", got, parsed, err, duration)
		}
	}
}

func TestQueueGroupUnknownReference(t *testing.T) {
	t.Parallel()

	queue := Queue{
		Connection: "",
		Worker:     nil,
		Wake:       true,
		Groups:     map[string]Group{mediaGroup: DefaultGroup(), DefaultGroupName: DefaultGroup()},
	}

	_, err := queue.Group("mail")
	if !errors.Is(err, ErrUnknownGroup) {
		t.Fatalf("got %v, want %v", err, ErrUnknownGroup)
	}

	for _, want := range []string{groupsPointer, `"mail"`, "configured: default, media"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}

	got, err := queue.Group(mediaGroup)
	if err != nil || !reflect.DeepEqual(got, DefaultGroup()) {
		t.Errorf("Group(media) = %+v, %v", got, err)
	}
}

func TestServeValidateNamesTheSetting(t *testing.T) {
	t.Parallel()

	serve := Defaults().Serve

	err := serve.Validate()
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}

	serve.Workers = 0

	err = serve.Validate()

	cfgErr, ok := errors.AsType[*Error](err)
	if !ok || cfgErr.Pointer != PointerWorkers || cfgErr.File != "" {
		t.Fatalf("workers 0: %v, want an Error at %s", err, PointerWorkers)
	}
}

func TestServeValidateRun(t *testing.T) {
	t.Parallel()

	for server, allowed := range map[Server]bool{
		ServerAuto: true, ServerOctane: true, ServerCommand: true, ServerArtisan: false, ServerFrankenPHP: false,
	} {
		serve := Defaults().Serve
		serve.Server = server
		serve.Run = Command{"octane-server", "--port={port}"}

		err := serve.Validate()
		if allowed {
			if err != nil {
				t.Errorf("server %s with run: %v, want nil", server, err)
			}

			continue
		}

		cfgErr, ok := errors.AsType[*Error](err)
		if !ok || cfgErr.Pointer != PointerServer || !errors.Is(err, errRunWithServer) {
			t.Errorf("server %s with run: %v, want %v at %s", server, err, errRunWithServer, PointerServer)
		}
	}
}

func TestCheckEnvName(t *testing.T) {
	t.Parallel()

	for name, valid := range map[string]bool{"": true, "testing": true, "../x": false, "a/b": false} {
		err := CheckEnvName(name)
		if (err == nil) != valid || (err != nil && !errors.Is(err, ErrInvalidEnv)) {
			t.Errorf("%q: %v, want valid=%v", name, err, valid)
		}
	}
}
