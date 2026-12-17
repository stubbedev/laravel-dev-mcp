package app

import (
	"cmp"
	"fmt"
	"os"

	"github.com/stubbedev/laraveld/internal/rundir"
)

const (
	docsURLEnv     = "LARAVELD_DOCS_URL"
	tokenEnv       = "LARAVELD_TOKEN" //nolint:gosec // G101: the name of the env var carrying the token, not a credential
	defaultDocsURL = "https://boost.laravel.com"
)

// Config holds the resolved server-wide settings. Per-repo settings (DB creds,
// paths, the PHP command of laraveld.yaml) are resolved per request from the
// Laravel project root, not here.
type Config struct {
	// DocsURL is the base URL for the docs_search proxy.
	DocsURL string
	// AuthToken, when set, requires HTTP clients to present it as a bearer token
	// (Authorization: Bearer <token>) or X-Mcp-Token header. Ignored for stdio.
	AuthToken string
	// StateHome is the base of the runtime directories of the apps'
	// running laraveld commands.
	StateHome string
}

func loadConfig() (Config, error) {
	stateHome, err := rundir.StateHome(os.Getenv)
	if err != nil {
		return Config{}, fmt.Errorf("resolve the state home: %w", err)
	}

	return Config{
		DocsURL:   cmp.Or(os.Getenv(docsURLEnv), defaultDocsURL),
		AuthToken: os.Getenv(tokenEnv),
		StateHome: stateHome,
	}, nil
}
