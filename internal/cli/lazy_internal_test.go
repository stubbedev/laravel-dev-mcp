package cli

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/lazy"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/testnet"
	"github.com/stubbedev/laraveld/internal/testwait"
)

const (
	echoServerEnv  = "LARAVELD_TEST_ECHO_SERVER_PORT"
	echoServerTest = "TestHelperEchoServer"
	lazyName       = "echo"
	lazyPing       = "ping"
)

func TestHelperEchoServer(t *testing.T) {
	t.Parallel()

	expanded := os.Getenv(echoServerEnv)
	if expanded == "" {
		t.Skip("runs only as the lazy process of TestUpStartsALazyProcessOnTheFirstConnection")
	}

	port := os.Getenv(serve.PortVar)
	if expanded != port {
		t.Fatalf("$%s = %q, want {port} replaced by $%s %q", echoServerEnv, expanded, serve.PortVar, port)
	}

	listener, err := lazy.Listen(t.Context(), net.JoinHostPort(serve.DefaultHost, port))
	if err != nil {
		t.Fatal(err)
	}

	for {
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}

		go func() {
			_, _ = io.Copy(conn, conn)
			_ = conn.Close()
		}()
	}
}

func lazyApp(t *testing.T) (fakeApp, int) {
	t.Helper()

	app := stackApp(t, plainLockJSON)
	port := testnet.FreePort(t)

	command, err := json.Marshal(devconfig.Command{os.Args[0], "-test.run=^" + echoServerTest + "$"})
	if err != nil {
		t.Fatal(err)
	}

	app.touch(t, devconfig.FileName, "idle: 1s\nprocesses:\n  "+lazyName+":\n    run: "+string(command)+
		"\n    port: "+strconv.Itoa(port)+"\n    lazy: true\n    env:\n      "+echoServerEnv+": \"{port}\"\n")

	return app, port
}

func requireEvent(t *testing.T, live *liveRun, kind supervise.Kind) eventLine {
	t.Helper()

	event := nextEvent(t, live)
	if event.Event != kind || event.Name != lazyName {
		t.Fatalf("event %+v, want %s %s; stderr: %s", event, lazyName, kind, live.stderr)
	}

	return event
}

func echoThrough(t *testing.T, port int) {
	t.Helper()

	conn, err := lazy.Dial(t.Context(), net.JoinHostPort(serve.DefaultHost, strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.Close() }()

	_, err = io.WriteString(conn, lazyPing)
	if err != nil {
		t.Fatal(err)
	}

	err = conn.SetReadDeadline(time.Now().Add(testwait.Timeout))
	if err != nil {
		t.Fatal(err)
	}

	reply := make([]byte, len(lazyPing))

	_, err = io.ReadFull(conn, reply)
	if err != nil || string(reply) != lazyPing {
		t.Fatalf("reply %q, %v; want %q", reply, err, lazyPing)
	}
}

func requireIdle(t *testing.T, app fakeApp, port int) {
	t.Helper()

	parts := app.status(t)
	if len(parts) != 1 || parts[0].State != rundir.PhaseIdle || parts[0].PID != 0 || parts[0].Port != port {
		t.Fatalf("status parts %+v, want %s idle on its public port %d", parts, lazyName, port)
	}
}

func TestUpStartsALazyProcessOnTheFirstConnection(t *testing.T) {
	t.Parallel()

	app, port := lazyApp(t)
	live := app.up(t, jsonArg, "--"+onlyFlag, lazyName)

	requireEvent(t, live, supervise.Kind(lazy.Idle))
	requireIdle(t, app, port)

	if parts := app.restart(t, lazyName); len(parts) != 1 || parts[0].State != rundir.PhaseIdle {
		t.Fatalf("restart of the idle part printed %+v, want it still idle", parts)
	}

	echoThrough(t, port)
	requireEvent(t, live, supervise.Kind(lazy.Waking))
	first := requireEvent(t, live, supervise.Started)

	requireEvent(t, live, supervise.Stopped)
	requireEvent(t, live, supervise.Kind(lazy.Idle))
	testwait.Gone(t, first.PID)
	requireIdle(t, app, port)

	echoThrough(t, port)
	requireEvent(t, live, supervise.Kind(lazy.Waking))
	second := requireEvent(t, live, supervise.Started)

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	testwait.Gone(t, second.PID)
}

func TestProcessPortReadsItsEnvKeyWithPortAsTheDefault(t *testing.T) {
	t.Parallel()

	env := map[string]string{"WEB_PORT": "3007", "BAD_PORT": "x"}
	lookup := func(key string) string { return env[key] }
	process := func(port devconfig.Port, key string) devconfig.Process {
		return devconfig.Process{
			Run:     nil,
			Watch:   false,
			Cwd:     "",
			Env:     nil,
			Port:    port,
			PortEnv: key,
			Lazy:    true,
			URL:     "",
		}
	}

	for _, test := range []struct {
		name    string
		process devconfig.Process
		want    int
		wantErr error
	}{
		{name: "the env key", process: process(3000, "WEB_PORT"), want: 3007, wantErr: nil},
		{name: "unset key, port as default", process: process(3000, "MISSING"), want: 3000, wantErr: nil},
		{name: "fixed port", process: process(3000, ""), want: 3000, wantErr: nil},
		{name: "unset key, no default", process: process(0, "MISSING"), want: 0, wantErr: errPortUnset},
		{name: "not a number", process: process(0, "BAD_PORT"), want: 0, wantErr: errPortRange},
	} {
		got, err := processPort(lookup, test.process)
		if got != test.want || !errors.Is(err, test.wantErr) {
			t.Errorf("%s: port %d, %v; want %d, %v", test.name, got, err, test.want, test.wantErr)
		}
	}
}

func TestAProcessURLIsItsUrlOnThePublicPort(t *testing.T) {
	t.Parallel()

	app := stackApp(t, plainLockJSON)

	part, err := processPart(newEnv(testHost(t, false, app.environ, new(fakeServer).serve)), loadedApp{
		root: app.root, cfg: devconfig.Defaults(), files: nil, groups: queue.DetectedGroups{}, php: nil,
		project: nil, include: nil, env: func(string) string { return "" },
	}, "web", devconfig.Process{
		Run: devconfig.Command{"x"}, Watch: false, Cwd: "", Env: nil,
		Port: 3007, PortEnv: "", Lazy: false, URL: "https://app.test:{port}/",
	})
	if err != nil || part.parts[0].URL != "https://app.test:3007/" {
		t.Fatalf("url %q, %v; want https://app.test:3007/", part.parts[0].URL, err)
	}
}

func TestLazyServeNeedsAServerProcess(t *testing.T) {
	t.Parallel()

	app := stackApp(t, plainLockJSON)
	app.touch(t, devconfig.FileName, "serve:\n  reload: [\"true\"]\n  lazy: true\n")

	got := app.run(t, serveName)
	if got.exit != exitUsage || !strings.Contains(got.stderr, errLazyUnmanaged.Error()) {
		t.Fatalf("exit = %d, stderr = %q; want %d and %q", got.exit, got.stderr, exitUsage, errLazyUnmanaged)
	}
}

func TestReadyDoesNotDialAnIdlePart(t *testing.T) {
	t.Parallel()

	listener, port := testnet.Listen(t)
	idle := rundir.Starting(lazyName).Idle("")
	idle.Host, idle.Port = serve.DefaultHost, port

	if !ready(t.Context(), []rundir.Part{idle}) {
		t.Fatal("an idle part is not ready")
	}

	tcp, isTCP := listener.(*net.TCPListener)
	if !isTCP {
		t.Fatalf("listener %T, want *net.TCPListener", listener)
	}

	err := tcp.SetDeadline(time.Now())
	if err != nil {
		t.Fatal(err)
	}

	conn, err := tcp.Accept()
	if err == nil {
		_ = conn.Close()

		t.Fatal("ready dialled the idle part, which would start it")
	}
}
