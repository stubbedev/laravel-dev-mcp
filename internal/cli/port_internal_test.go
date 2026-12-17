package cli

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/testfs"
)

const (
	octanePortKey = "OCTANE_PORT"
	procTCPHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
)

func TestResolvePort(t *testing.T) {
	t.Parallel()

	keys := []string{serve.PortVar, octanePortKey}
	cases := []struct {
		name string
		flag int
		env  map[string]string
		want int
		err  error
	}{
		{"default", 0, map[string]string{}, 8000, nil},
		{"env key", 0, map[string]string{octanePortKey: "8100"}, 8100, nil},
		{"$PORT beats the env key", 0, map[string]string{serve.PortVar: "8200", octanePortKey: "8100"}, 8200, nil},
		{"--port beats $PORT", 8300, map[string]string{serve.PortVar: "8200", octanePortKey: "8100"}, 8300, nil},
		{"not a number", 0, map[string]string{serve.PortVar: "http"}, 0, errPortRange},
		{"out of range", 0, map[string]string{octanePortKey: "70000"}, 0, errPortRange},
		{"negative flag", -1, map[string]string{}, 0, errPortRange},
	}

	for _, tc := range cases {
		got, err := resolvePort(tc.flag, func(key string) string { return tc.env[key] }, keys, 8000)
		if got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("%s: resolvePort = %d, %v; want %d, %v", tc.name, got, err, tc.want, tc.err)
		}
	}
}

func TestAppEnvPrefersTheProcessEnvironment(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	testfs.Write(t, filepath.Join(root, laravel.DotEnv),
		"OCTANE_PORT=8100\nSERVER_PORT=8400\nREVERB_SERVER_PORT=8500\n")

	project := laraveltest.New(t, root, laravel.Options{
		EnvName: "", PHP: nil, Cache: nil,
		ProcessEnv: environLookup([]string{octanePortKey + "=9000", "REVERB_SERVER_PORT=", "A=b=c"}),
	})
	lookup := appEnv(project)

	if got := lookup(octanePortKey); got != "9000" {
		t.Errorf("%s = %q, want the process value", octanePortKey, got)
	}

	if got := lookup("SERVER_PORT"); got != "8400" {
		t.Errorf("SERVER_PORT = %q, want the .env value", got)
	}

	if got := lookup("REVERB_SERVER_PORT"); got != "" {
		t.Errorf("REVERB_SERVER_PORT = %q, want the empty process value over the .env value", got)
	}

	if got := lookup("A"); got != "b=c" {
		t.Errorf("A = %q, want the value after the first =", got)
	}
}

func TestAppEnvReadsTheEnvAsLaravelCastsIt(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	testfs.Write(t, filepath.Join(root, laravel.DotEnv), "SERVER_PORT=null\nOCTANE_PORT=\"'8100'\"\n")

	project := laraveltest.New(t, root, laravel.Options{EnvName: "", PHP: nil, Cache: nil, ProcessEnv: nil})
	lookup := appEnv(project)

	if got := lookup(octanePortKey); got != "8100" {
		t.Errorf("%s = %q, want the quotes env() strips stripped", octanePortKey, got)
	}

	if got := lookup("SERVER_PORT"); got != "" {
		t.Errorf("SERVER_PORT = %q, want empty for env()'s null", got)
	}
}

func TestPortHolder(t *testing.T) {
	t.Parallel()

	proc := fstest.MapFS{
		procTCP: procFile(procTCPHeader +
			"   0: 0100007F:1F40 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 4242 1\n" +
			"   1: 0100007F:1F40 0100007F:9C40 01 00000000:00000000 00:00000000 00000000  1000        0 4343 1\n"),
		procTCP6:       procFile(procTCPHeader),
		"self/fd/3":    procLink("socket:[4242]"),
		"77/fd/0":      procLink("/dev/null"),
		"77/fd/4":      procLink("socket:[4343]"),
		"77/cmdline":   procFile("php\x00artisan\x00tinker\x00"),
		"4123/fd/9":    procLink("socket:[4242]"),
		"4123/cmdline": procFile("php\x00artisan\x00serve\x00"),
	}

	holder, found := portHolder(proc, 8000)
	if !found || holder != "pid 4123 (php artisan serve)" {
		t.Fatalf("holder of 8000 = %q (found %v), want pid 4123 (php artisan serve)", holder, found)
	}

	if holder, found := portHolder(proc, 8001); found {
		t.Fatalf("holder of 8001 = %q, want none", holder)
	}
}

func TestCheckPortFreeNamesTheHolder(t *testing.T) {
	t.Parallel()

	listener, port := listen(t)

	err := checkPortFree(t.Context(), serve.DefaultHost, port)
	if !errors.Is(err, errPortInUse) {
		t.Fatalf("err = %v, want the port in use", err)
	}

	if runtime.GOOS == "linux" && !strings.Contains(err.Error(), "pid "+strconv.Itoa(os.Getpid())+" (") {
		t.Fatalf("err = %v, want it to name this process", err)
	}

	err = listener.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = checkPortFree(t.Context(), serve.DefaultHost, port)
	if err != nil {
		t.Fatalf("a released port: %v", err)
	}
}

// testPortBase and testPortSpan bound the ports testPort hands out: below
// the kernel's ephemeral range, which listening on port 0 and outgoing
// connections draw from, so no other test of the run is given one of them.
const (
	testPortBase = 20000
	testPortSpan = 12000
)

//nolint:gochecknoglobals // the one sequence of test ports every test of the package draws from
var testPorts atomic.Int64

// listen listens on a port that no other test of this process is handed.
func listen(t *testing.T) (net.Listener, int) {
	t.Helper()

	offset := int64(os.Getpid()) % testPortSpan

	for range testPortSpan {
		port := testPortBase + int((offset+testPorts.Add(1))%testPortSpan)

		listener, err := new(
			net.ListenConfig,
		).Listen(t.Context(), "tcp", net.JoinHostPort(serve.DefaultHost, strconv.Itoa(port)))
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}

		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = listener.Close() })

		return listener, port
	}

	t.Fatalf("no free port in %d-%d", testPortBase, testPortBase+testPortSpan)

	return nil, 0
}

// testPort is a port that is free now and that no other test of this
// process is handed.
func testPort(t *testing.T) int {
	t.Helper()

	listener, port := listen(t)

	err := listener.Close()
	if err != nil {
		t.Fatal(err)
	}

	return port
}

func procFile(content string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(content), Mode: 0, ModTime: time.Time{}, Sys: nil}
}

func procLink(target string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(target), Mode: fs.ModeSymlink, ModTime: time.Time{}, Sys: nil}
}
