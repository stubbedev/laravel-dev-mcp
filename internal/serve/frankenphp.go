package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/stubbedev/laraveld/internal/atomicfile"
	"github.com/stubbedev/laraveld/internal/procgroup"
)

// FrankenPHPShimCommand is the hidden command of laraveld's own executable
// that the frankenphp shim runs.
const FrankenPHPShimCommand = "__frankenphp"

const (
	// FrankenPHPCaptureEnv names the file the shim writes the frankenphp run
	// it is asked for to.
	FrankenPHPCaptureEnv = "LARAVELD_FRANKENPHP_CAPTURE"
	// FrankenPHPBinaryEnv is the real frankenphp the shim runs for anything
	// but a run.
	FrankenPHPBinaryEnv = "LARAVELD_FRANKENPHP_BINARY"
)

const (
	frankenPHPRun      = "run"
	pathVar            = "PATH"
	caddyLoggerVar     = "CADDY_SERVER_LOGGER"
	caddyConsoleLogger = "console"
	scratchPattern     = frankenPHPBin + ".*"
	shimDir            = "bin"
	captureFile        = "run.json"
	scratchMode        = 0o700
	shimMode           = 0o700
	captureMode        = 0o600
	executableBits     = 0o111
)

var (
	errShimUnset       = errors.New("is not set; the " + frankenPHPBin + " shim runs only under laraveld serve")
	errNoFrankenPHP    = errors.New(frankenPHPBin + " is neither on PATH nor in the app root")
	errNoFrankenPHPRun = errors.New("exited without starting " + frankenPHPBin + " " + frankenPHPRun)
)

// FrankenPHPRun is a frankenphp run as Octane starts it: its arguments after
// the program, its whole environment and its working directory.
type FrankenPHPRun struct {
	Args []string `json:"args"`
	Env  []string `json:"env"`
	Dir  string   `json:"dir"`
}

// Shim is one run of the frankenphp shim, which Octane takes for frankenphp.
type Shim struct {
	// Args are the arguments after the program.
	Args []string
	// Getenv reads the shim's environment.
	Getenv func(string) string
	// Environ is the shim's whole environment.
	Environ []string
	// Dir is the shim's working directory.
	Dir string
	// Exec replaces the process with argv0, as syscall.Exec does.
	Exec func(argv0 string, argv, envv []string) error
}

// Run writes a frankenphp run, as FrankenPHPRun JSON, to the file
// FrankenPHPCaptureEnv names, replacing the file whole; anything else, such
// as build-info or php-cli, execs the real frankenphp FrankenPHPBinaryEnv
// names with the same arguments and environment.
func (s Shim) Run() error {
	if len(s.Args) > 0 && s.Args[0] == frankenPHPRun {
		capture, err := s.required(FrankenPHPCaptureEnv)
		if err != nil {
			return err
		}

		raw, err := json.Marshal(FrankenPHPRun{Args: s.Args, Env: s.Environ, Dir: s.Dir})
		if err != nil {
			return fmt.Errorf("encode the %s %s: %w", frankenPHPBin, frankenPHPRun, err)
		}

		return atomicfile.Write(capture, raw, captureMode) //nolint:wrapcheck // Write names the file itself
	}

	binary, err := s.required(FrankenPHPBinaryEnv)
	if err != nil {
		return err
	}

	err = s.Exec(binary, slices.Concat([]string{binary}, s.Args), s.Environ)
	if err != nil {
		return fmt.Errorf("run %s: %w", binary, err)
	}

	return nil
}

func (s Shim) required(key string) (string, error) {
	value := s.Getenv(key)
	if value == "" {
		return "", fmt.Errorf("%s %w", key, errShimUnset)
	}

	return value, nil
}

// OctaneFrankenPHP starts Octane on FrankenPHP without Octane's resident
// manager, a booted PHP process that only supervises frankenphp and rewrites
// its logs. Octane still works out the exact frankenphp run, so it cannot
// drift across Octane versions: the start command runs with a shim first on
// PATH that writes down the run Octane asks for and exits, which makes the
// manager stop and exit too; then that run starts as the server's group.
type OctaneFrankenPHP struct {
	// Start starts a command as its own process group.
	Start func(procgroup.Spec) (*procgroup.Group, error)
	// Executable is laraveld's own executable, which the shim runs.
	Executable string
	// Scratch is the private directory each start makes its own directory
	// in, for the shim and the run it writes down.
	Scratch string
	// Grace is how long stopping the start command waits after SIGTERM.
	Grace time.Duration
}

// Run runs spec, the start command, with the shim, waits until its whole
// group is gone, so the manager's octane:stop cannot reach the new server,
// and starts the frankenphp run it asked for with the run's environment and
// directory, logging to the console, and spec's output. The real frankenphp
// is the first on spec's PATH, else the one in spec's directory, as Octane
// looks it up. When the start command exits without asking for a run, its
// output and exit code go to spec.Stderr and its exited group is returned,
// so the server counts as crashed. When ctx ends first it stops the start
// command's group and returns ctx's error.
func (o OctaneFrankenPHP) Run(ctx context.Context, spec procgroup.Spec) (*procgroup.Group, error) {
	binary, err := findFrankenPHP(spec)
	if err != nil {
		return nil, err
	}

	scratch, err := os.MkdirTemp(o.Scratch, scratchPattern)
	if err != nil {
		return nil, fmt.Errorf("create the %s shim directory: %w", frankenPHPBin, err)
	}

	defer func() { _ = os.RemoveAll(scratch) }()

	shim, err := o.writeShim(scratch)
	if err != nil {
		return nil, err
	}

	capture := filepath.Join(scratch, captureFile)
	output := new(bytes.Buffer)
	starter := spec
	starter.Env = environWith(slices.Concat(spec.Env, []string{
		FrankenPHPCaptureEnv + "=" + capture, FrankenPHPBinaryEnv + "=" + binary,
	}), pathVar, prependPath(shim, environValue(spec.Env, pathVar)))
	starter.Stdout, starter.Stderr = output, output

	group, err := o.runToEnd(ctx, starter)
	if err != nil {
		return nil, err
	}

	run, captured, err := readRun(capture)
	if err != nil {
		return nil, err
	}

	if !captured {
		_, err = fmt.Fprintf(spec.Stderr, "%s%q %v, exit code %d\n", output, spec.Argv, errNoFrankenPHPRun,
			group.ExitCode())
		if err != nil {
			return nil, fmt.Errorf("report the output of %q: %w", spec.Argv, err)
		}

		return group, nil
	}

	return o.Start(run.spec(binary, shim, spec))
}

func (o OctaneFrankenPHP) writeShim(scratch string) (string, error) {
	dir := filepath.Join(scratch, shimDir)

	err := os.Mkdir(dir, scratchMode)
	if err != nil {
		return "", fmt.Errorf("create the %s shim directory: %w", frankenPHPBin, err)
	}

	script := "#!/bin/sh\nexec " + shellQuote(o.Executable) + " " + FrankenPHPShimCommand + " \"$@\"\n"

	err = atomicfile.Write(filepath.Join(dir, frankenPHPBin), []byte(script), shimMode)
	if err != nil {
		return "", fmt.Errorf("write the %s shim: %w", frankenPHPBin, err)
	}

	return dir, nil
}

func (o OctaneFrankenPHP) runToEnd(ctx context.Context, spec procgroup.Spec) (*procgroup.Group, error) {
	group, err := o.Start(spec)
	if err != nil {
		return nil, fmt.Errorf("run %q: %w", spec.Argv, err)
	}

	select {
	case <-group.Done():
	case <-ctx.Done():
		return nil, errors.Join(fmt.Errorf("run %q: %w", spec.Argv, ctx.Err()),
			group.Stop(context.WithoutCancel(ctx), o.Grace))
	}

	err = group.Stop(context.WithoutCancel(ctx), 0)
	if err != nil {
		return nil, fmt.Errorf("stop what %q left running: %w", spec.Argv, err)
	}

	err = ctx.Err()
	if err != nil {
		return nil, fmt.Errorf("run %q: %w", spec.Argv, err)
	}

	return group, nil
}

func readRun(path string) (FrankenPHPRun, bool, error) {
	var run FrankenPHPRun

	raw, err := os.ReadFile(path) //nolint:gosec // G304: the file of our own scratch directory
	if errors.Is(err, fs.ErrNotExist) {
		return run, false, nil
	}

	if err != nil {
		return run, false, fmt.Errorf("read the %s %s Octane asked for: %w", frankenPHPBin, frankenPHPRun, err)
	}

	err = json.Unmarshal(raw, &run)
	if err != nil {
		return run, false, fmt.Errorf("parse %s: %w", path, err)
	}

	return run, true, nil
}

// spec is the run started as binary with output's streams, its environment
// without the shim and logging to the console, as Octane's manager rewrote
// the JSON logs it asks for.
func (r FrankenPHPRun) spec(binary, shim string, output procgroup.Spec) procgroup.Spec {
	env := slices.DeleteFunc(slices.Clone(r.Env), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")

		return key == FrankenPHPCaptureEnv || key == FrankenPHPBinaryEnv
	})
	path := slices.DeleteFunc(filepath.SplitList(environValue(env, pathVar)), func(dir string) bool {
		return dir == shim
	})
	env = environWith(environWith(env, pathVar, strings.Join(path, string(os.PathListSeparator))),
		caddyLoggerVar, caddyConsoleLogger)

	return procgroup.Spec{
		Argv:   slices.Concat([]string{binary}, r.Args),
		Dir:    r.Dir,
		Env:    env,
		Stdout: output.Stdout,
		Stderr: output.Stderr,
	}
}

func findFrankenPHP(spec procgroup.Spec) (string, error) {
	dirs := slices.Concat(filepath.SplitList(environValue(spec.Env, pathVar)), []string{spec.Dir})

	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(spec.Dir, dir)
		}

		path := filepath.Join(dir, frankenPHPBin)

		info, err := os.Stat(path)
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&executableBits != 0 {
			return path, nil
		}
	}

	return "", errNoFrankenPHP
}

// environValue is the value of key in env, the last entry winning as it
// does for a started process; empty when unset.
func environValue(env []string, key string) string {
	for _, entry := range slices.Backward(env) {
		name, value, _ := strings.Cut(entry, "=")
		if name == key {
			return value
		}
	}

	return ""
}

func environWith(env []string, key, value string) []string {
	env = slices.DeleteFunc(slices.Clone(env), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")

		return name == key
	})

	return append(env, key+"="+value)
}

func prependPath(dir, path string) string {
	if path == "" {
		return dir
	}

	return dir + string(os.PathListSeparator) + path
}

func shellQuote(word string) string {
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}
