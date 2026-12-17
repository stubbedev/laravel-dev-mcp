package cli

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/clock/clocktest"
	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/testnet"
	"github.com/stubbedev/laraveld/internal/testwait"
	"github.com/stubbedev/laraveld/internal/ws"
)

const (
	openProcess = "docs"
	viteURL     = "http://127.0.0.1:5173"
	processURL  = "http://127.0.0.1:8080"
	serveURL    = "http://127.0.0.1:8000"
	wsURL       = "ws://127.0.0.1:8080"
)

var errNoBrowserHere = errors.New("no browser here")

func openStates(urls map[string]string) []rundir.Part {
	states := make([]rundir.Part, 0, len(urls))

	for _, name := range []string{stack.ServeName, stack.WSName, openProcess, stack.ViteName} {
		state := rundir.Starting(name)
		state.URL = urls[name]
		states = append(states, state)
	}

	return states
}

func openParts() []stack.Part {
	process := func(name string) stack.Part {
		return stack.Part{
			Name: name, Kind: stack.Process, Watch: false, Group: "", Process: noProcessConfig(), WS: noWSChoice(),
		}
	}

	return []stack.Part{
		{
			Name:    stack.ServeName,
			Kind:    stack.Serve,
			Watch:   true,
			Group:   "",
			Process: noProcessConfig(),
			WS:      noWSChoice(),
		},
		{
			Name:    stack.WSName,
			Kind:    stack.WebSocket,
			Watch:   true,
			Group:   "",
			Process: noProcessConfig(),
			WS:      noWSChoice(),
		},
		process(openProcess),
		process(stack.ViteName),
	}
}

func noProcessConfig() devconfig.Process {
	return devconfig.Process{Run: nil, Watch: false, Cwd: "", Env: nil, Port: 0, PortEnv: "", Lazy: false, URL: ""}
}

func noWSChoice() ws.Choice {
	var none ws.Choice

	return none
}

func TestOpenTargetPrefersViteThenAProcessThenServe(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		urls map[string]string
		want string
	}{
		{
			"vite",
			map[string]string{stack.ServeName: serveURL, openProcess: processURL, stack.ViteName: viteURL},
			viteURL,
		},
		{
			"process",
			map[string]string{stack.ServeName: serveURL, stack.WSName: wsURL, openProcess: processURL},
			processURL,
		},
		{"serve", map[string]string{stack.ServeName: serveURL, stack.WSName: wsURL}, serveURL},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, err := openRequest{name: "", source: "--" + openFlag}.target(openParts(), openStates(test.urls))
			if err != nil || got.URL != test.want {
				t.Fatalf("target = %q, %v; want %q", got.URL, err, test.want)
			}
		})
	}
}

func TestOpenTargetNeedsAPartWithAURL(t *testing.T) {
	t.Parallel()

	states := openStates(map[string]string{stack.WSName: wsURL, openProcess: processURL})

	cases := []struct {
		name    string
		request openRequest
		states  []rundir.Part
		want    error
	}{
		{"nothing", openRequest{name: "", source: "--" + openFlag}, openStates(nil), errNothingToOpen},
		{"not running", openRequest{name: "horizon", source: "--" + openPartFlag}, states, errNotInRun},
		{"no URL", openRequest{name: stack.ViteName, source: "--" + openPartFlag}, states, errNoURL},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			_, err := test.request.target(openParts(), test.states)
			if !errors.Is(err, test.want) {
				t.Fatalf("target error = %v, want %v", err, test.want)
			}
		})
	}

	got, err := openRequest{name: stack.WSName, source: "--" + openPartFlag}.target(openParts(), states)
	if err != nil || got.Name != stack.WSName {
		t.Fatalf("target = %+v, %v; want the part --%s names", got, err, openPartFlag)
	}
}

func TestOpenSwitchRequest(t *testing.T) {
	t.Parallel()

	configured := devconfig.Defaults()
	configured.Open = stack.ViteName

	cases := []struct {
		name   string
		flags  openSwitch
		cfg    devconfig.Config
		want   *openRequest
		errorr error
	}{
		{"none", openSwitch{open: false, noOpen: false, part: ""}, devconfig.Defaults(), nil, nil},
		{
			"open",
			openSwitch{open: true, noOpen: false, part: ""},
			devconfig.Defaults(),
			&openRequest{name: "", source: "--" + openFlag}, nil,
		},
		{
			"part",
			openSwitch{open: false, noOpen: false, part: openProcess},
			configured,
			&openRequest{name: openProcess, source: "--" + openPartFlag}, nil,
		},
		{
			"config",
			openSwitch{open: false, noOpen: false, part: ""},
			configured,
			&openRequest{name: stack.ViteName, source: openSetting}, nil,
		},
		{
			"config with open",
			openSwitch{open: true, noOpen: false, part: ""},
			configured,
			&openRequest{name: stack.ViteName, source: openSetting}, nil,
		},
		{"no-open", openSwitch{open: false, noOpen: true, part: ""}, configured, nil, nil},
		{"both", openSwitch{open: true, noOpen: true, part: ""}, devconfig.Defaults(), nil, errOpenAndNoOpen},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, err := test.flags.request(test.cfg)
			if !errors.Is(err, test.errorr) {
				t.Fatalf("request error = %v, want %v", err, test.errorr)
			}

			if (got == nil) != (test.want == nil) || got != nil && *got != *test.want {
				t.Fatalf("request = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestBrowserURLOpensAnUnspecifiedHostOnLoopback(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{
		"http://0.0.0.0:8000":  "http://127.0.0.1:8000",
		"http://[::]:8000/":    "http://127.0.0.1:8000/",
		"http://localhost:800": "http://localhost:800",
		serveURL:               serveURL,
	} {
		got, err := browserURL(raw)
		if err != nil || got != want {
			t.Errorf("browserURL(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
}

type openRig struct {
	part   atomic.Pointer[rundir.Part]
	opened chan string
	status *lockedBuffer
	done   chan struct{}
}

func startOpen(t *testing.T, clk clock.Clock, initial rundir.Part, open opener) *openRig {
	t.Helper()

	rig := &openRig{
		part:   atomic.Pointer[rundir.Part]{},
		opened: make(chan string, 1),
		status: new(lockedBuffer),
		done:   make(chan struct{}),
	}
	rig.part.Store(&initial)

	process := testHost(t, false, nil, nil)
	process.stderr = rig.status
	out := newEnv(process).Output()

	recording := func(ctx context.Context, address string) error {
		rig.opened <- address

		return open(ctx, address)
	}

	go func() {
		defer close(rig.done)

		browserOpen{part: initial, open: recording, clock: clk}.run(t.Context(), out,
			func(name string) (rundir.Part, bool) {
				part := rig.part.Load()

				return *part, part.Name == name
			})
	}()

	t.Cleanup(func() { <-rig.done })

	return rig
}

func (r *openRig) awaitDone(t *testing.T) {
	t.Helper()

	select {
	case <-r.done:
	case <-time.After(testwait.Timeout):
		t.Fatal("opening did not finish")
	}
}

func (r *openRig) awaitOpened(t *testing.T) string {
	t.Helper()

	select {
	case address := <-r.opened:
		return address
	case <-time.After(testwait.Timeout):
		t.Fatalf("nothing opened; status: %s", r.status)
	}

	return ""
}

func listeningPart(port int) rundir.Part {
	part := rundir.Starting(openProcess)
	part.Host, part.Port = serve.DefaultHost, port
	part.URL = serve.HTTPScheme + part.Address()

	return part
}

func openedFine(context.Context, string) error { return nil }

func TestBrowserOpenWaitsUntilThePartAcceptsConnections(t *testing.T) {
	t.Parallel()

	_, port := testnet.Listen(t)

	starting := listeningPart(port)
	rig := startOpen(t, clock.System{}, starting, openedFine)

	select {
	case address := <-rig.opened:
		t.Fatalf("opened %s while the part was starting", address)
	case <-time.After(3 * waitEvery):
	}

	running := starting.Start(1)
	rig.part.Store(&running)

	if got := rig.awaitOpened(t); got != starting.URL {
		t.Fatalf("opened %q, want %q", got, starting.URL)
	}

	rig.awaitDone(t)

	if !strings.Contains(rig.status.String(), "opened "+starting.URL) {
		t.Fatalf("status = %q, want it to say what was opened", rig.status)
	}
}

func TestBrowserOpenOpensAnIdlePartAtOnce(t *testing.T) {
	t.Parallel()

	idle := listeningPart(testnet.FreePort(t)).Idle("")
	rig := startOpen(t, clock.System{}, idle, openedFine)

	if got := rig.awaitOpened(t); got != idle.URL {
		t.Fatalf("opened %q, want %q", got, idle.URL)
	}
}

func TestBrowserOpenReportsAPartThatDoesNotComeUp(t *testing.T) {
	t.Parallel()

	clk := clocktest.New(time.Unix(0, 0))
	rig := startOpen(t, clk, listeningPart(testnet.FreePort(t)), openedFine)

	clk.Next(t, openTimeout).Fire()
	rig.awaitDone(t)

	if len(rig.opened) != 0 || !strings.Contains(rig.status.String(), errNotUp.Error()) {
		t.Fatalf("opened %d, status %q; want nothing opened and %q", len(rig.opened), rig.status, errNotUp)
	}
}

func TestBrowserOpenReportsTheOpenersFailure(t *testing.T) {
	t.Parallel()

	idle := listeningPart(testnet.FreePort(t)).Idle("")
	rig := startOpen(t, clock.System{}, idle, func(context.Context, string) error { return errNoBrowserHere })

	rig.awaitOpened(t)
	rig.awaitDone(t)

	if !strings.Contains(rig.status.String(), errNoBrowserHere.Error()) {
		t.Fatalf("status = %q, want the opener's error", rig.status)
	}
}

func TestUpOpensALazyPartAtOnce(t *testing.T) {
	t.Parallel()

	app, port := lazyApp(t)
	opened := make(chan string, 1)

	live := startLive(t, app.environ, func(ctx context.Context, process host) int {
		process.openURL = func(_ context.Context, address string) error {
			opened <- address

			return nil
		}

		return run(ctx, []string{"-C", app.root, upName, "--" + openFlag}, process)
	})

	want := serve.HTTPScheme + serve.DefaultHost + ":" + strconv.Itoa(port)

	select {
	case got := <-opened:
		if got != want {
			t.Fatalf("opened %q, want %q", got, want)
		}
	case <-time.After(testwait.Timeout):
		t.Fatalf("nothing opened; stderr: %s", live.stderr)
	}
}
