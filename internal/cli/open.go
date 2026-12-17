package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"runtime"
	"slices"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/stack"
)

const (
	openFlag     = "open"
	noOpenFlag   = "no-open"
	openPartFlag = "open-part"
	openSetting  = "open in " + devconfig.FileName
	openTimeout  = 2 * time.Minute
	notRanked    = -1
)

var (
	errOpenAndNoOpen = errors.New("--" + noOpenFlag + " cannot be combined with --" + openFlag + " or --" +
		openPartFlag)
	errNotInRun      = errors.New("does not run in this " + upName)
	errNoURL         = errors.New("has no URL")
	errNothingToOpen = errors.New("no part to open: " + stack.ViteName + ", a process with a port, or " +
		serveName + " with a URL")
	errNoBrowser = errors.New("no command opens a browser")
	errNotUp     = errors.New("did not come up")
)

// opener opens url in the default browser without waiting for it.
type opener func(ctx context.Context, address string) error

// openSwitch is up's --open, --no-open and --open-part.
type openSwitch struct {
	open   bool
	noOpen bool
	part   string
}

// openRequest is the part up opens: the one named name, or when name is
// empty the one openRanks prefers; source is where name comes from.
type openRequest struct {
	name   string
	source string
}

// browserOpen opens part's URL once part is up.
type browserOpen struct {
	part  rundir.Part
	open  opener
	clock clock.Clock
}

func openHelp() string {
	return "--" + openFlag + " opens a part's URL in the browser once it accepts connections, or at once when it is " +
		"lazy and " + string(rundir.PhaseIdle) + ": the part --" + openPartFlag + " names, else open in " +
		devconfig.FileName + ", else " + stack.ViteName + " with a port, a process with a port, or " + serveName +
		". --" + openPartFlag + " and open in " + devconfig.FileName + " open without --" + openFlag + "; --" +
		noOpenFlag + " does not. A part that is not up after " + devconfig.Duration(openTimeout).String() +
		" is not opened, and the " +
		"stack runs on either way."
}

func (s *openSwitch) register(flags *pflag.FlagSet) {
	flags.BoolVar(&s.open, openFlag, false, "open a part's URL in the browser once it is up")
	flags.BoolVar(&s.noOpen, noOpenFlag, false, "do not open the part open in "+devconfig.FileName+" names")
	flags.StringVar(&s.part, openPartFlag, "", "open this part's URL in the browser once it is up")
}

// request is what s and cfg ask up to open, or nil for nothing.
func (s *openSwitch) request(cfg devconfig.Config) (*openRequest, error) {
	switch {
	case s.noOpen && (s.open || s.part != ""):
		return nil, errOpenAndNoOpen
	case s.noOpen:
		return nil, nil //nolint:nilnil // nil is the request to open nothing
	case s.part != "":
		return &openRequest{name: s.part, source: "--" + openPartFlag}, nil
	case cfg.Open != "":
		return &openRequest{name: cfg.Open, source: openSetting}, nil
	case s.open:
		return &openRequest{name: "", source: "--" + openFlag}, nil
	}

	return nil, nil //nolint:nilnil // nil is the request to open nothing
}

// target is the state of the part r opens among the parts that run.
func (r openRequest) target(parts []stack.Part, states []rundir.Part) (rundir.Part, error) {
	if r.name == "" {
		return preferredTarget(parts, states)
	}

	state, found := stateNamed(states, r.name)

	switch {
	case !found:
		return rundir.Part{}, fmt.Errorf("%s: %s %w", r.source, r.name, errNotInRun)
	case state.URL == "":
		return rundir.Part{}, fmt.Errorf("%s: %s %w", r.source, r.name, errNoURL)
	}

	return state, nil
}

func preferredTarget(parts []stack.Part, states []rundir.Part) (rundir.Part, error) {
	ranked := slices.DeleteFunc(slices.Clone(parts), func(part stack.Part) bool { return openRank(part) == notRanked })
	slices.SortStableFunc(ranked, func(a, b stack.Part) int { return cmp.Compare(openRank(a), openRank(b)) })

	for _, part := range ranked {
		state, found := stateNamed(states, part.Name)
		if found && state.URL != "" {
			return state, nil
		}
	}

	return rundir.Part{}, fmt.Errorf("--%s: %w", openFlag, errNothingToOpen)
}

func openRank(part stack.Part) int {
	switch {
	case part.Name == stack.ViteName:
		return 0
	case part.Kind == stack.Process:
		return 1
	case part.Kind == stack.Serve:
		return 2 //nolint:mnd // the rank after processes
	}

	return notRanked
}

func stateNamed(states []rundir.Part, name string) (rundir.Part, bool) {
	index := slices.IndexFunc(states, func(state rundir.Part) bool { return state.Name == name })
	if index < 0 {
		var none rundir.Part

		return none, false
	}

	return states[index], true
}

// run opens b's part once current reports it up, or reports in a status line
// on out that it did not come up within openTimeout or could not be opened.
func (b browserOpen) run(ctx context.Context, out Output, current func(name string) (rundir.Part, bool)) {
	address, err := browserURL(b.part.URL)
	if err != nil {
		out.Statusf("not opening %s: %v", b.part.Name, err)

		return
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	fire, stop := b.clock.Timer(openTimeout)
	defer stop()

	go func() {
		select {
		case <-fire:
			cancel(errNotUp)
		case <-ctx.Done():
		}
	}()

	isUp := pollUntil(ctx, func(ctx context.Context) bool {
		part, found := current(b.part.Name)

		return found && partReady(ctx, part)
	})

	switch {
	case !isUp && errors.Is(context.Cause(ctx), errNotUp):
		out.Statusf("%s %v in %s; not opening %s", b.part.Name, errNotUp, openTimeout, address)
	case !isUp:
	default:
		b.openAt(ctx, out, address)
	}
}

func (b browserOpen) openAt(ctx context.Context, out Output, address string) {
	err := b.open(ctx, address)
	if err != nil {
		out.Statusf("open %s in the browser: %v", address, err)

		return
	}

	out.Statusf("opened %s", address)
}

// browserURL is raw with an unspecified host, which a browser cannot
// connect to, replaced by the loopback address.
func browserURL(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse the URL %q: %w", raw, err)
	}

	if net.ParseIP(parsed.Hostname()).IsUnspecified() {
		parsed.Host = net.JoinHostPort(serve.DefaultHost, parsed.Port())
	}

	return parsed.String(), nil
}

// openInBrowser starts the platform's opener on address in a process group
// of its own, without stdio, and reaps it without waiting for it.
func openInBrowser(ctx context.Context, address string) error {
	name, found := browserCommand()
	if !found {
		return fmt.Errorf("open %s on %s: %w", address, runtime.GOOS, errNoBrowser)
	}

	//nolint:gosec // name is one of browserCommand's constants
	cmd := exec.CommandContext(context.WithoutCancel(ctx), name, address)
	cmd.SysProcAttr = new(syscall.SysProcAttr)
	cmd.SysProcAttr.Setpgid = true

	err := cmd.Start()
	if err != nil {
		return fmt.Errorf("run %s %s: %w", name, address, err)
	}

	go func() { _ = cmd.Wait() }()

	return nil
}

func browserCommand() (string, bool) {
	switch runtime.GOOS {
	case "linux":
		return "xdg-open", true
	case "darwin":
		return "open", true
	}

	return "", false
}
