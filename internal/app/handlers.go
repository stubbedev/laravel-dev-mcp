package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/laravel"
)

// appDebugKey is the config key of the app's debug mode.
const appDebugKey = "app.debug"

// appDebug is config('app.debug') as Laravel tests it, by its PHP
// truthiness, so false when it is unset, as config() then returns null. note
// is resolveLossyConfig's when the value could only be read statically.
func appDebug(ctx context.Context, proj *laravel.Project) (bool, string, error) {
	static, err := proj.Config(appDebugKey)
	if errors.Is(err, fs.ErrNotExist) {
		return false, "", nil
	}

	if err != nil {
		return false, "", fmt.Errorf("read config(%q): %w", appDebugKey, err)
	}

	resolved, note := resolveLossyConfig(ctx, proj, appDebugKey, static)

	return laravel.PHPTruthy(resolved.Value), note, nil
}

func appInfo(ctx context.Context, req *mcp.CallToolRequest) (toolResult, error) {
	proj, err := resolveProject(ctx, req, liveEnv)
	if err != nil {
		return toolResult{}, err
	}

	debug, note, err := appDebug(ctx, proj)
	if err != nil {
		return toolResult{}, err
	}

	type pkg struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}

	info := struct {
		Root           string `json:"root"`
		PHPVersion     string `json:"php_version,omitempty"`
		LaravelVersion string `json:"laravel_version,omitempty"`
		AppName        string `json:"app_name,omitempty"`
		AppEnv         string `json:"app_env,omitempty"`
		AppDebug       bool   `json:"app_debug"`
		Note           string `json:"note,omitempty"`
		Telescope      bool   `json:"telescope_installed"`
		Packages       []pkg  `json:"packages"`
	}{
		Root:           proj.Root(),
		PHPVersion:     proj.PHPVersion(ctx),
		LaravelVersion: "", // from composer.lock below
		AppName:        proj.EnvOr("APP_NAME", ""),
		AppEnv:         proj.EnvOr("APP_ENV", ""),
		AppDebug:       debug,
		Note:           note,
		Telescope:      proj.HasPackage(laravel.TelescopePackage),
		Packages:       nil,
	}

	lock, lockErr := proj.ComposerLock()
	if lockErr == nil {
		for _, lockPkg := range lock.All() {
			if lockPkg.Name == laravel.FrameworkPackage {
				info.LaravelVersion = lockPkg.Version
			}

			info.Packages = append(info.Packages, pkg(lockPkg))
		}

		slices.SortFunc(info.Packages, func(a, b pkg) int { return cmp.Compare(a.Name, b.Name) })
	}

	return jsonResult(ctx, info), nil
}
