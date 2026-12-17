package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
)

// toolEnv is what tool calls share beyond their arguments: the server settings,
// the parsed-file caches, built once per process, the server's environment
// and its clock.
type toolEnv struct {
	cfg        Config
	cache      *laravel.Cache
	configs    *devconfig.Cache
	getenv     func(string) string
	processEnv func(string) (string, bool)
	clock      clock.Clock
}

func newToolEnv(cfg Config) toolEnv {
	return toolEnv{
		cfg:        cfg,
		cache:      laravel.NewCache(),
		configs:    devconfig.NewCache(),
		getenv:     os.Getenv,
		processEnv: os.LookupEnv,
		clock:      clock.System{},
	}
}

type toolEnvKey struct{}

func ctxWithToolEnv(ctx context.Context, env toolEnv) context.Context {
	return context.WithValue(ctx, toolEnvKey{}, env)
}

var errNoToolEnv = errors.New("tool call context carries no tool environment")

func toolEnvFromCtx(ctx context.Context) (toolEnv, error) {
	env, ok := ctx.Value(toolEnvKey{}).(toolEnv)
	if !ok {
		return toolEnv{}, errNoToolEnv
	}

	return env, nil
}

// toolNow is the current time on the clock of the in-flight call.
func toolNow(ctx context.Context) (time.Time, error) {
	env, err := toolEnvFromCtx(ctx)
	if err != nil {
		return time.Time{}, err
	}

	return env.clock.Now(), nil
}

// liveEnv selects the app's live environment (.env) in resolveProject.
const liveEnv = ""

// resolveProject picks the Laravel project for the in-flight call, as
// resolveRoot does, and builds it with the PHP command of its laraveld.yaml
// for envName; envName selects the environment, as laravel.Options.EnvName
// does. An invalid configuration file is an error naming the file and the
// JSON pointer.
func resolveProject(ctx context.Context, req *mcp.CallToolRequest, envName string) (*laravel.Project, error) {
	env, err := toolEnvFromCtx(ctx)
	if err != nil {
		return nil, err
	}

	root, err := resolveRoot(ctx, req)
	if err != nil {
		return nil, err
	}

	cfg, _, err := env.configs.Load(root, envName)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", devconfig.FileName, err)
	}

	return env.project(root, envName, cfg.PHP)
}

// project is the Laravel project at root for envName, running artisan under
// configured unless the server's environment overrides it. An env file
// phpdotenv rejects is an error wrapping laravel.ErrInvalidEnvFile.
func (env toolEnv) project(root, envName string, configured devconfig.Command) (*laravel.Project, error) {
	php, err := devconfig.PHPCommand(env.getenv, configured)
	if err != nil {
		return nil, fmt.Errorf("choose the PHP command: %w", err)
	}

	project, err := laravel.New(root, laravel.Options{
		EnvName: envName, PHP: php, Cache: env.cache, ProcessEnv: env.processEnv,
	})
	if err != nil {
		return nil, fmt.Errorf("load the Laravel app: %w", err)
	}

	return project, nil
}

// resolveRoot picks the Laravel app root for the in-flight call from the MCP
// roots (header-pinned or session), falling back to the process working
// directory. It prefers a root that actually looks like a Laravel app.
func resolveRoot(ctx context.Context, req *mcp.CallToolRequest) (string, error) {
	var candidates []string

	for _, r := range resolveRoots(ctx, req) {
		if p := r.path(); p != "" {
			candidates = append(candidates, p)
		}
	}

	cwd, err := os.Getwd()
	if err == nil {
		candidates = append(candidates, cwd)
	}

	// First, a candidate that is a Laravel app.
	for _, candidate := range candidates {
		if laravel.IsRoot(candidate) {
			abs, _ := filepath.Abs(candidate)

			return abs, nil
		}
	}
	// Else the first existing directory (lets tools give a precise error).
	for _, candidate := range candidates {
		info, statErr := os.Stat(candidate)
		if statErr == nil && info.IsDir() {
			abs, _ := filepath.Abs(candidate)

			return "", fmt.Errorf("%s %w", abs, errLaravelNotApp)
		}
	}

	return "", errLaravelNoRoot
}

// Root resolution failures, worded as the fix the user should make.
var (
	errLaravelNotApp = errors.New(
		"does not look like a Laravel app (no artisan/composer.json); " +
			"set the MCP root or X-Mcp-Root header to the app directory",
	)
	errLaravelNoRoot = errors.New(
		"no Laravel project root found; run from the app directory, or set the MCP root / X-Mcp-Root header",
	)
)
