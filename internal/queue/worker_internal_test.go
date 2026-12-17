//go:build unix

package queue

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/devconfig"
)

const (
	godebugAsyncPreemptOff = godebugKey + "=" + asyncPreemptOffSetting
	testPath               = "PATH=/usr/bin"
	testPHP                = "php"
	testArtisan            = "artisan"
	testConnName           = "conn"
	testLowQueue           = "low"
	testMemoryOption       = "--memory=256"
	testWorkerOptions      = "--sleep=1 --tries=1 --timeout=60 " + testMemoryOption
)

func testCommand() []string { return []string{testPHP, testArtisan} }

type envCase struct {
	name    string
	command []string
	environ []string
	want    []string
}

func godebugCases() []envCase {
	frankenPHP := []string{"/usr/local/bin/" + frankenPHPBinary, "php-cli", testArtisan}

	return []envCase{
		{
			name:    "plain php is left alone",
			command: testCommand(),
			environ: []string{testPath},
			want:    []string{testPath},
		},
		{
			name:    "frankenphp without GODEBUG gets it",
			command: frankenPHP,
			environ: []string{testPath},
			want:    []string{testPath, godebugAsyncPreemptOff},
		},
		{
			name:    "appended to an unrelated setting",
			command: frankenPHP,
			environ: []string{"GODEBUG=madvdontneed=1", testPath},
			want:    []string{"GODEBUG=madvdontneed=1," + asyncPreemptOffSetting, testPath},
		},
		{
			name:    "an empty GODEBUG gets the setting alone",
			command: frankenPHP,
			environ: []string{"GODEBUG="},
			want:    []string{godebugAsyncPreemptOff},
		},
		{
			name:    "left alone when asyncpreemptoff is set",
			command: frankenPHP,
			environ: []string{"GODEBUG=madvdontneed=1,asyncpreemptoff=0"},
			want:    []string{"GODEBUG=madvdontneed=1,asyncpreemptoff=0"},
		},
		{
			name:    "the last GODEBUG is the one that counts",
			command: frankenPHP,
			environ: []string{"GODEBUG=asyncpreemptoff=0", "GODEBUG=x=1"},
			want:    []string{"GODEBUG=asyncpreemptoff=0", "GODEBUG=x=1," + asyncPreemptOffSetting},
		},
	}
}

func TestWorkerEnvGodebugRule(t *testing.T) {
	t.Parallel()

	for _, envCase := range godebugCases() {
		environ := slices.Clone(envCase.environ)
		workers := Workers{Command: envCase.command, Connection: testConnection(DriverRedis), EnvName: ""}

		got := workers.Env(environ)
		if !slices.Equal(got, envCase.want) {
			t.Errorf("%s: Env(%q) = %q, want %q", envCase.name, envCase.environ, got, envCase.want)
		}

		if !slices.Equal(environ, envCase.environ) {
			t.Errorf("%s: Env modified its input to %q", envCase.name, environ)
		}
	}
}

type argvCase struct {
	name    string
	driver  Driver
	envName string
	depths  []Depth
	want    []string
}

func depthsOf(pending, reserved, delayed [3]int64) []Depth {
	queues := [...]string{testHighQueue, defaultQueue, testLowQueue}
	out := make([]Depth, len(queues))

	for index, queue := range queues {
		out[index] = Depth{
			Queue:    queue,
			Pending:  pending[index],
			Reserved: reserved[index],
			Delayed:  delayed[index],
			NextDue:  time.Time{},
		}
	}

	return out
}

func wantArgv(queues string, extra ...string) []string {
	return slices.Concat(
		testCommand(),
		[]string{workCommand, testConnName, "--queue=" + queues},
		strings.Fields(testWorkerOptions),
		extra,
	)
}

func argvCases() []argvCase {
	depths := depthsOf([3]int64{0, 4, 1}, [3]int64{2, 0, 0}, [3]int64{0, 0, 3})
	idle := depthsOf([3]int64{0, 0, 0}, [3]int64{0, 0, 0}, [3]int64{0, 0, 9})
	every := testHighQueue + "," + defaultQueue + "," + testLowQueue

	return []argvCase{
		{
			name:    "redis workers get every queue and no --max-time",
			driver:  DriverRedis,
			envName: "",
			depths:  depths,
			want:    wantArgv(every),
		},
		{
			name:    "database workers get the queues with pending jobs and --max-time",
			driver:  DriverDatabase,
			envName: "staging",
			depths:  depths,
			want:    wantArgv(defaultQueue+","+testLowQueue, "--max-time=60", "--env=staging"),
		},
		{
			name:    "a database worker started while idle gets every queue",
			driver:  DriverDatabase,
			envName: "",
			depths:  idle,
			want:    wantArgv(every, "--max-time=60"),
		},
	}
}

func TestWorkerArgv(t *testing.T) {
	t.Parallel()

	for _, argvCase := range argvCases() {
		conn := testConnection(argvCase.driver)
		group := newTestGroup(t, conn, func(g *devconfig.Group) {
			g.Queues = []string{testHighQueue, defaultQueue, testLowQueue}
		})
		workers := Workers{Command: testCommand(), Connection: conn, EnvName: argvCase.envName}

		got := workers.argv(group, argvCase.depths)
		if !slices.Equal(got, argvCase.want) {
			t.Errorf("%s:\n got %q\nwant %q", argvCase.name, got, argvCase.want)
		}
	}
}

func TestWorkerArgvVerbose(t *testing.T) {
	t.Parallel()

	conn := testConnection(DriverRedis)
	group := newTestGroup(t, conn, func(g *devconfig.Group) { g.Verbose = true })
	workers := Workers{Command: testCommand(), Connection: conn, EnvName: ""}

	want := wantArgv(defaultQueue, verboseFlag)
	if got := workers.argv(group, nil); !slices.Equal(got, want) {
		t.Errorf("argv:\n got %q\nwant %q", got, want)
	}
}
