package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/stubbedev/laraveld/internal/app"
	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/watchshare"
	"github.com/stubbedev/laraveld/version"
)

const (
	maxShortLength = 60
	jsonArg        = "--" + jsonFlag
	extraArg       = "extra"
	pathVar        = "PATH"
	appDir         = "app"
	stagingEnv     = "staging"
	trueCommand    = "true"
	mailGroup      = "mail"
	anyHost        = "0.0.0.0"
	envHTTPAddress = "5.6.7.8:1"
)

var (
	errTestCause = errors.New("cause")
	errTwoLines  = errors.New("line one\nline two")
)

type runResult struct {
	exit   int
	stdout string
	stderr string
}

type fakeServer struct {
	transports []app.Transport
}

func (f *fakeServer) serve(_ context.Context, transport app.Transport) error {
	f.transports = append(f.transports, transport)

	return nil
}

// testHost is a host with env as its environment, plus a state home of its
// own unless env names one.
func testHost(
	t *testing.T,
	stdinTerminal bool,
	env map[string]string,
	serveMCP func(context.Context, app.Transport) error,
) host {
	t.Helper()

	if _, ok := env[rundir.StateHomeEnv]; !ok {
		env = maps.Clone(env)
		if env == nil {
			env = map[string]string{}
		}

		env[rundir.StateHomeEnv] = t.TempDir()
	}

	return host{
		stdin:          io.NopCloser(strings.NewReader("")),
		stdout:         new(bytes.Buffer),
		stderr:         new(bytes.Buffer),
		stdinTerminal:  stdinTerminal,
		stdoutTerminal: false,
		stderrTerminal: false,
		getenv:         func(key string) string { return env[key] },
		environ: func() []string {
			out := make([]string, 0, len(env))
			for key, value := range env {
				out = append(out, key+"="+value)
			}

			return out
		},
		serveMCP: serveMCP,
		groups:   newGroupSet(),
		clock:    clock.System{},
		openURL: func(_ context.Context, address string) error {
			t.Errorf("opened %s in the browser", address)

			return nil
		},
		spawnWatcher: spawnWatcherInProcess,
	}
}

func spawnWatcherInProcess(req watchshare.Request) (<-chan error, error) {
	exited := make(chan error, 1)

	go func() { exited <- watchshare.Serve(context.Background(), req, watchshare.Linger) }()

	return exited, nil
}

// shortTempDir is a temporary directory short enough for control sockets
// below it, which t.TempDir's names are not.
func runWith(t *testing.T, process host, args ...string) runResult {
	t.Helper()

	stdout, stdoutOK := process.stdout.(*bytes.Buffer)
	stderr, stderrOK := process.stderr.(*bytes.Buffer)

	if !stdoutOK || !stderrOK {
		t.Fatal("runWith needs buffered stdout and stderr")
	}

	exit := run(t.Context(), args, process)

	return runResult{exit: exit, stdout: stdout.String(), stderr: stderr.String()}
}

func runFake(t *testing.T, args ...string) runResult {
	t.Helper()

	return runWith(t, testHost(t, false, nil, new(fakeServer).serve), args...)
}

func TestNoCommandOnPipeSpeaksMCP(t *testing.T) {
	t.Parallel()

	stdinReader, stdinWriter := io.Pipe()
	stdoutReader, stdoutWriter := io.Pipe()

	process := testHost(t, false, nil, app.RunMCP)
	process.stdin = stdinReader
	process.stdout = stdoutWriter

	exited := make(chan int, 1)

	go func() {
		exited <- run(t.Context(), nil, process)
	}()

	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
		`"capabilities":{},"clientInfo":{"name":"test","version":"1"}}}` + "\n"

	_, err := io.WriteString(stdinWriter, initialize)
	if err != nil {
		t.Fatalf("write initialize: %v", err)
	}

	line, err := bufio.NewReader(stdoutReader).ReadBytes('\n')
	if err != nil {
		t.Fatalf("read initialize response: %v", err)
	}

	if initializedServer(t, line) != version.Name {
		t.Fatalf("initialize response = %s", line)
	}

	err = stdinWriter.Close()
	if err != nil {
		t.Fatalf("close stdin: %v", err)
	}

	if exit := <-exited; exit != exitOK {
		t.Fatalf("exit = %d after the client closed stdin, want %d", exit, exitOK)
	}
}

func TestMCPRepliesToRequestsWhenStdinClosesRightAfter(t *testing.T) {
	t.Parallel()

	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
		`"capabilities":{},"clientInfo":{"name":"test","version":"1"}}}` + "\n"
	listTools := `{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n"

	process := testHost(t, false, nil, app.RunMCP)
	process.stdin = io.NopCloser(strings.NewReader(initialize + listTools))

	got := runWith(t, process, mcpName)
	if got.exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr:\n%s", got.exit, exitOK, got.stderr)
	}

	replies := map[any]*jsonrpc.Response{}

	for line := range strings.Lines(got.stdout) {
		message, err := jsonrpc.DecodeMessage([]byte(line))
		if err != nil {
			t.Fatalf("decode %s: %v", line, err)
		}

		if response, ok := message.(*jsonrpc.Response); ok {
			replies[response.ID.Raw()] = response
		}
	}

	for _, id := range []int64{1, 2} {
		if reply := replies[id]; reply == nil || reply.Error != nil {
			t.Errorf("reply to request %d = %+v, want a result; stdout:\n%s", id, reply, got.stdout)
		}
	}
}

func initializedServer(t *testing.T, line []byte) string {
	t.Helper()

	message, err := jsonrpc.DecodeMessage(line)
	if err != nil {
		t.Fatalf("decode %s: %v", line, err)
	}

	response, ok := message.(*jsonrpc.Response)
	if !ok || response.ID.Raw() != int64(1) {
		t.Fatalf("initialize response = %s, want the response to request 1", line)
	}

	var result mcp.InitializeResult

	err = json.Unmarshal(response.Result, &result)
	if err != nil || result.ServerInfo == nil {
		t.Fatalf("decode the initialize result %s: %v", response.Result, err)
	}

	return result.ServerInfo.Name
}

func TestNoCommandOnTerminalPrintsHelp(t *testing.T) {
	t.Parallel()

	server := new(fakeServer)
	got := runWith(t, testHost(t, true, nil, server.serve))

	if got.exit != exitUsage {
		t.Fatalf("exit = %d, want %d", got.exit, exitUsage)
	}

	for _, want := range []string{"Available Commands:", mcpName, versionName, "Error: no command given"} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, got.stderr)
		}
	}

	if got.stdout != "" {
		t.Errorf("stdout = %q, want nothing", got.stdout)
	}

	if len(server.transports) != 0 {
		t.Errorf("served MCP on a terminal: %v", server.transports)
	}
}

func TestNoCommandOnTerminalWithHTTPServes(t *testing.T) {
	t.Parallel()

	server := new(fakeServer)
	got := runWith(t, testHost(t, true, nil, server.serve), "--http")

	if got.exit != exitOK || len(server.transports) != 1 {
		t.Fatalf("exit = %d, transports = %v; want one served transport", got.exit, server.transports)
	}
}

func TestHTTPSpellings(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		args []string
		env  map[string]string
		want app.HTTP
	}{
		{
			name: "bare",
			args: []string{"--http"},
			env:  nil,
			want: app.HTTP{Addr: app.DefaultHTTPAddr, Path: app.DefaultHTTPPath, Listening: nil},
		},
		{
			name: "address and path without slash",
			args: []string{"--http=1.2.3.4:9", "--http-path=mcp2"},
			env:  nil,
			want: app.HTTP{Addr: "1.2.3.4:9", Path: "/mcp2", Listening: nil},
		},
		{
			name: "flags win over env",
			args: []string{"--http=1.2.3.4:9"},
			env:  map[string]string{envHTTPAddr: envHTTPAddress, envHTTPPath: "/env"},
			want: app.HTTP{Addr: "1.2.3.4:9", Path: "/env", Listening: nil},
		},
		{
			name: "truthy env",
			args: nil,
			env:  map[string]string{envHTTP: " Yes ", envHTTPPath: "/custom"},
			want: app.HTTP{Addr: app.DefaultHTTPAddr, Path: "/custom", Listening: nil},
		},
		{
			name: "address env",
			args: nil,
			env:  map[string]string{envHTTPAddr: envHTTPAddress},
			want: app.HTTP{Addr: envHTTPAddress, Path: app.DefaultHTTPPath, Listening: nil},
		},
	}

	for _, spelling := range cases {
		t.Run(spelling.name, func(t *testing.T) {
			t.Parallel()

			for _, args := range [][]string{spelling.args, append([]string{mcpName}, spelling.args...)} {
				assertServesHTTP(t, spelling.env, args, spelling.want)
			}
		})
	}
}

func assertServesHTTP(t *testing.T, env map[string]string, args []string, want app.HTTP) {
	t.Helper()

	server := new(fakeServer)

	got := runWith(t, testHost(t, false, env, server.serve), args...)
	if got.exit != exitOK || len(server.transports) != 1 {
		t.Fatalf("%v: exit = %d, transports = %v, stderr = %s", args, got.exit, server.transports, got.stderr)
	}

	endpoint, ok := server.transports[0].(app.HTTP)
	if !ok {
		t.Fatalf("%v: transport = %#v, want HTTP", args, server.transports[0])
	}

	if endpoint.Addr != want.Addr || endpoint.Path != want.Path || endpoint.Listening == nil {
		t.Fatalf("%v: endpoint = %+v, want %+v with a Listening callback", args, endpoint, want)
	}
}

func TestMCPWithoutHTTPServesStdio(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{nil, {mcpName}} {
		server := new(fakeServer)
		process := testHost(t, false, map[string]string{envHTTP: "0"}, server.serve)

		got := runWith(t, process, args...)
		if got.exit != exitOK || len(server.transports) != 1 {
			t.Fatalf("%v: exit = %d, transports = %v", args, got.exit, server.transports)
		}

		want := app.Stdio{In: process.stdin, Out: process.stdout}
		if server.transports[0] != want {
			t.Fatalf("%v: transport = %#v, want %#v", args, server.transports[0], want)
		}
	}
}

func TestQuietSilencesListening(t *testing.T) {
	t.Parallel()

	listened := func(args ...string) string {
		process := testHost(t, false, nil, func(_ context.Context, transport app.Transport) error {
			endpoint, ok := transport.(app.HTTP)
			if !ok {
				t.Fatalf("transport = %#v, want HTTP", transport)
			}

			endpoint.Listening("http://127.0.0.1:1/mcp")

			return nil
		})

		return runWith(t, process, args...).stderr
	}

	got := listened(mcpName, "--"+httpFlag)
	if got != statusPrefix+"listening on http://127.0.0.1:1/mcp (MCP Streamable HTTP)\n" {
		t.Errorf("status = %q", got)
	}

	if got := listened("-q", mcpName, "--"+httpFlag); got != "" {
		t.Errorf("status with -q = %q, want nothing", got)
	}
}

func watchedApp(t *testing.T) string {
	t.Helper()

	root := laraveltest.App(t, nil)
	testfs.Mkdir(t, filepath.Join(root, appDir))

	return root
}

func modelsDir(t *testing.T, root string) string {
	t.Helper()

	dir := filepath.Join(root, appDir, "Models")
	testfs.Mkdir(t, dir)

	return dir
}

func parsedEnv(t *testing.T, args ...string) *Env {
	t.Helper()

	env := newEnv(testHost(t, false, nil, new(fakeServer).serve))
	root := newRootCmd(env)
	root.SetArgs(append(args, versionName))
	root.SetOut(io.Discard)

	err := root.ExecuteContext(t.Context())
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}

	return env
}

func TestRootFromDirFlag(t *testing.T) {
	t.Parallel()

	root := laraveltest.App(t, nil)
	sub := modelsDir(t, root)

	for _, args := range [][]string{{"-C", sub}, {"--dir=" + root}} {
		got, err := parsedEnv(t, args...).Root()
		if err != nil || got != root {
			t.Fatalf("%v: Root() = %q, %v; want %q", args, got, err, root)
		}
	}
}

func TestRootSearchesUpFromWorkingDirectory(t *testing.T) {
	root := laraveltest.App(t, nil)
	sub := modelsDir(t, root)
	t.Chdir(sub)

	got, err := parsedEnv(t).Root()
	if err != nil || got != root {
		t.Fatalf("Root() = %q, %v; want %q", got, err, root)
	}
}

func TestRootOutsideAppIsNotFound(t *testing.T) {
	t.Parallel()

	_, err := parsedEnv(t, "-C", t.TempDir()).Root()
	if got := classify(err); got.exit != exitNotFound {
		t.Fatalf("classify(%v) = %+v, want exit %d", err, got, exitNotFound)
	}

	if hints := adviceOf(err).Hints; len(hints) == 0 {
		t.Fatalf("no hint on %v", err)
	}

	_, err = parsedEnv(t, "-C", filepath.Join(t.TempDir(), "missing")).Root()
	if got := classify(err); got.exit != exitNotFound {
		t.Fatalf("missing -C: classify(%v) = %+v, want exit %d", err, got, exitNotFound)
	}
}

func TestJSONErrorShape(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{jsonArg, "mpc"}, {"mpc", jsonArg}} {
		got := runFake(t, args...)
		if got.exit != exitUsage {
			t.Fatalf("%v: exit = %d, want %d", args, got.exit, exitUsage)
		}

		want := `{"error":{"code":"usage","message":"unknown command \"mpc\""}}` + "\n"
		if got.stderr != want {
			t.Fatalf("%v: stderr = %q, want %q", args, got.stderr, want)
		}
	}
}

func TestUnknownCommandSuggestsClosest(t *testing.T) {
	t.Parallel()

	got := runFake(t, "mcpp")
	want := statusPrefix + "Error: unknown command \"mcpp\"\n" +
		"  Did you mean this? mcp\n" +
		"  Hint: run `laraveld --help` for usage\n"

	if got.exit != exitUsage || got.stderr != want {
		t.Fatalf("exit = %d, stderr = %q; want %d, %q", got.exit, got.stderr, exitUsage, want)
	}
}

func TestUsageErrors(t *testing.T) {
	t.Parallel()

	usages := [][]string{
		{"--bogus"},
		{mcpName, extraArg},
		{versionName, "--nope"},
		{jsonArg, "--" + plainFlag, versionName},
	}
	for _, args := range usages {
		if got := runFake(t, args...); got.exit != exitUsage {
			t.Errorf("%v: exit = %d, want %d; stderr = %s", args, got.exit, exitUsage, got.stderr)
		}
	}
}

func TestExitCodes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		err  error
		code string
		exit int
	}{
		{err: errTestCause, code: "failed", exit: 1},
		{err: invalid(errTestCause), code: "usage", exit: 2},
		{err: notFound(errTestCause), code: "not_found", exit: 4},
		{err: fmt.Errorf("queue: %w", devconfig.ErrUnknownGroup), code: "not_found", exit: 4},
		{err: &TimeoutError{Advice: noAdvice(), Err: errTestCause}, code: "timeout", exit: 5},
		{err: context.DeadlineExceeded, code: "timeout", exit: 5},
		{err: context.Canceled, code: "interrupted", exit: 130},
		{err: errors.Join(errTestCause, notFound(errTestCause)), code: "failed", exit: 1},
	}

	for _, tc := range cases {
		if got := classify(tc.err); got.code != tc.code || got.exit != tc.exit {
			t.Errorf("classify(%v) = %+v, want %s/%d", tc.err, got, tc.code, tc.exit)
		}
	}

	failing := func(err error) func(context.Context, app.Transport) error {
		return func(context.Context, app.Transport) error { return err }
	}

	for err, want := range map[error]int{errTestCause: exitFailure, context.Canceled: exitInterrupted} {
		if got := runWith(t, testHost(t, false, nil, failing(err)), mcpName); got.exit != want {
			t.Errorf("mcp failing with %v: exit = %d, want %d", err, got.exit, want)
		}
	}
}

func TestVersion(t *testing.T) {
	t.Parallel()

	want := versionString() + "\n"

	for _, args := range [][]string{{"--version"}, {"-v"}, {versionName}} {
		if got := runFake(t, args...); got.exit != exitOK || got.stdout != want {
			t.Errorf("%v: exit = %d, stdout = %q; want %q", args, got.exit, got.stdout, want)
		}
	}

	got := runFake(t, versionName, jsonArg)

	var result versionResult

	err := json.Unmarshal([]byte(got.stdout), &result)
	if err != nil || result.Version == "" {
		t.Fatalf("version --json = %q: %v", got.stdout, err)
	}
}

func TestErrorColour(t *testing.T) {
	t.Parallel()

	render := func(env map[string]string, args ...string) string {
		process := testHost(t, false, env, new(fakeServer).serve)
		process.stdoutTerminal = true
		process.stderrTerminal = true

		return runWith(t, process, args...).stderr
	}

	if got := render(nil, "mpc"); !strings.Contains(got, "\x1b[") {
		t.Errorf("no colour on a terminal: %q", got)
	}

	if got := render(map[string]string{noColorEnv: "1"}, "mpc"); strings.Contains(got, "\x1b[") {
		t.Errorf("colour with NO_COLOR: %q", got)
	}

	if got := render(nil, "--plain", "mpc"); strings.Contains(got, "\x1b[") {
		t.Errorf("colour with --plain: %q", got)
	}
}

func TestMultiLineErrorIndents(t *testing.T) {
	t.Parallel()

	err := &UsageError{
		Alternatives: []string{"a", "b"}, Hints: []string{"first\nsecond"},
		Err: errTwoLines,
	}
	want := "laraveld: Error: line one\n" +
		"                 line two\n" +
		"  Did you mean one of these?\n" +
		"      a\n" +
		"      b\n" +
		"  Hint: first\n" +
		"        second\n"

	if got := renderError(err, uncolored); got != want {
		t.Fatalf("renderError =\n%s\nwant\n%s", got, want)
	}
}

func TestHelpLint(t *testing.T) {
	t.Parallel()

	var walk func(cmd *cobra.Command)

	walk = func(cmd *cobra.Command) {
		name := cmd.CommandPath()

		if cmd.Short == "" || len(cmd.Short) > maxShortLength {
			t.Errorf("%s: Short %q must be 1 to %d characters", name, cmd.Short, maxShortLength)
		}

		if cmd.Example == "" {
			t.Errorf("%s: no Example", name)
		}

		if cmd.Args == nil {
			t.Errorf("%s: no Args validator", name)
		}

		cmd.LocalFlags().VisitAll(func(flag *pflag.Flag) {
			if flag.Usage == "" {
				t.Errorf("%s: flag --%s has no usage text", name, flag.Name)
			}
		})

		for _, sub := range cmd.Commands() {
			walk(sub)
		}
	}

	walk(newRootCmd(newEnv(testHost(t, false, nil, new(fakeServer).serve))))
}
