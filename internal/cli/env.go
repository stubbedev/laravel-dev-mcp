package cli

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/pflag"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/version"
)

const (
	noColorEnv = "NO_COLOR"
	envFlag    = "env"
	jsonFlag   = "json"
	plainFlag  = "plain"
)

var (
	errJSONAndPlain = errors.New("--" + jsonFlag + " and --" + plainFlag + " cannot be combined")
	errNotDirectory = errors.New("not a directory")
)

// Env is what every command runs with: the process it runs in and the global
// flags. Commands hold it from construction and read it once their flags are
// parsed.
type Env struct {
	process host
	dir     string
	envName string
	json    bool
	plain   bool
	quiet   bool
}

func newEnv(process host) *Env {
	return &Env{process: process, dir: "", envName: "", json: false, plain: false, quiet: false}
}

// EnvName is the environment --env selects; empty is the app's own .env.
func (e *Env) EnvName() string { return e.envName }

// Root is the Laravel app the command acts on: the nearest directory at or
// above -C (default: the working directory) that has an artisan file.
func (e *Env) Root() (string, error) {
	dir := cmp.Or(e.dir, ".")

	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", notFound(fmt.Errorf("-C: %w", err))
	}

	if err != nil {
		return "", fmt.Errorf("-C: %w", err)
	}

	if !info.IsDir() {
		return "", invalid(fmt.Errorf("-C %s: %w", dir, errNotDirectory))
	}

	root, err := laravel.FindRoot(dir)
	if errors.Is(err, laravel.ErrNoRoot) {
		return "", &NotFoundError{
			Alternatives: nil,
			Hints:        []string{"run " + version.Name + " inside a Laravel app, or name one with -C <dir>"},
			Err:          err,
		}
	}

	if err != nil {
		return "", fmt.Errorf("find the Laravel app: %w", err)
	}

	return root, nil
}

type loadedApp struct {
	root    string
	cfg     devconfig.Config
	files   []string
	groups  queue.DetectedGroups
	php     devconfig.Command
	project *laravel.Project
	include []string
	env     func(string) string
}

// Output is where the command writes, as the global flags and the process's
// terminals ask.
func (e *Env) Output() Output {
	mode := e.outputMode()

	paint := uncolored
	if mode == modeStyled && e.process.stderrTerminal && e.process.getenv(noColorEnv) == "" {
		paint = colored
	}

	childStdout := e.process.stdout
	if mode == modeJSON {
		childStdout = e.process.stderr
	}

	return Output{
		stdout:      e.process.stdout,
		stderr:      e.process.stderr,
		status:      e.process.stderr,
		prefix:      statusPrefix,
		childStdout: childStdout,
		childStderr: e.process.stderr,
		mode:        mode,
		quiet:       e.quiet,
		paint:       paint,
		observe:     unobserved,
	}
}

func (a loadedApp) watching() watchSet {
	return watchSet{include: a.include, exclude: a.cfg.Watch.Exclude}
}

func (a loadedApp) queueConfig() (devconfig.Queue, error) {
	cfg, _, err := a.groups.Config()
	if err != nil {
		return cfg, fmt.Errorf("plan the queue: %w", err)
	}

	return cfg, nil
}

func (e *Env) registerFlags(flags *pflag.FlagSet) {
	flags.StringVarP(&e.dir, "dir", "C", e.dir,
		"the Laravel app to act on; default: the nearest ancestor with an artisan file")
	flags.StringVar(&e.envName, envFlag, e.envName,
		"read .env.<name> instead of .env when it exists, as artisan --env does (and phpunit.xml for testing)")
	flags.BoolVar(&e.json, jsonFlag, e.json, "machine-readable JSON output")
	flags.BoolVar(&e.plain, plainFlag, e.plain, "plain text without colour; the default when stdout is not a terminal")
	flags.BoolVarP(&e.quiet, "quiet", "q", e.quiet, "no status lines on stderr")
}

func (e *Env) validate() error {
	if e.json && e.plain {
		return invalid(errJSONAndPlain)
	}

	err := devconfig.CheckEnvName(e.envName)
	if err != nil {
		return invalid(fmt.Errorf("--%s: %w", envFlag, err))
	}

	return nil
}

func (e *Env) loadApp() (loadedApp, error) {
	root, err := e.Root()
	if err != nil {
		return loadedApp{}, err
	}

	cfg, files, err := devconfig.Load(root, e.envName)
	if err != nil {
		return loadedApp{}, fmt.Errorf("load %s: %w", devconfig.FileName, err)
	}

	php, err := devconfig.PHPCommand(e.process.getenv, cfg.PHP)
	if err != nil {
		return loadedApp{}, fmt.Errorf("choose the PHP command: %w", err)
	}

	project, err := laravel.New(root, laravel.Options{
		EnvName: e.envName, PHP: php, Cache: nil, ProcessEnv: e.processEnv(),
	})
	if err != nil {
		return loadedApp{}, fmt.Errorf("load the Laravel app: %w", err)
	}

	return loadedApp{
		root:    root,
		cfg:     cfg,
		files:   files,
		groups:  queue.DetectGroups(project, cfg.Queue),
		php:     php,
		project: project,
		include: withEnvFile(cfg.Watch.Include, project.EnvFileName()),
		env:     appEnv(project),
	}, nil
}

func (e *Env) appRuntime() (appRuntime, error) {
	root, err := e.Root()
	if err != nil {
		return appRuntime{}, err
	}

	dir, err := runtimeDir(e, root)
	if err != nil {
		return appRuntime{}, err
	}

	return appRuntime{root: root, dir: dir}, nil
}

func (e *Env) outputMode() outputMode {
	switch {
	case e.json:
		return modeJSON
	case !e.plain && e.process.stdoutTerminal:
		return modeStyled
	default:
		return modePlain
	}
}

func (e *Env) processEnv() func(string) (string, bool) { return environLookup(e.process.environ()) }

func environLookup(environ []string) func(string) (string, bool) {
	vars := make(map[string]string, len(environ))

	for _, entry := range environ {
		key, value, _ := strings.Cut(entry, "=")
		if _, seen := vars[key]; !seen {
			vars[key] = value
		}
	}

	return func(key string) (string, bool) {
		value, set := vars[key]

		return value, set
	}
}
