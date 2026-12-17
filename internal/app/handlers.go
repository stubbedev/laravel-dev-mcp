package app

import (
	"cmp"
	"context"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/laravel"
)

func appInfo(ctx context.Context, req *mcp.CallToolRequest) (toolResult, error) {
	proj, err := resolveProject(ctx, req, liveEnv)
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
		AppDebug       string `json:"app_debug,omitempty"`
		Telescope      bool   `json:"telescope_installed"`
		Packages       []pkg  `json:"packages"`
	}{
		Root:           proj.Root(),
		PHPVersion:     proj.PHPVersion(ctx),
		LaravelVersion: "", // from composer.lock below
		AppName:        proj.EnvOr("APP_NAME", ""),
		AppEnv:         proj.EnvOr("APP_ENV", ""),
		AppDebug:       proj.EnvOr("APP_DEBUG", ""),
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
