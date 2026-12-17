package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/dbconn"
)

// maxQueryRows caps rows returned by db_query to keep results readable.
const maxQueryRows = 500

var errDBQueryRequired = errors.New("query is required")

func dbConnections(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (toolResult, error) {
	proj, err := resolveProject(ctx, req, argString(args, "env"))
	if err != nil {
		return toolResult{}, err
	}

	// Prefer the fully-parsed config/database.php (lists every connection).
	if out, ok := connectionsFromConfig(ctx, proj); ok {
		return jsonResult(ctx, out), nil
	}

	return jsonResult(ctx, connectionsFromEnv(proj)), nil
}

// connectionsFromConfig lists every connection in config/database.php, with
// passwords masked; false when the config can't be read.
func connectionsFromConfig(ctx context.Context, proj *laravel.Project) (map[string]any, bool) {
	static, err := proj.Config(keyDatabase)
	if err != nil || !static.Found {
		return nil, false
	}

	dbcfg := static.Value
	note := ""
	// If connections are defined via spreads/dynamic code, re-resolve the
	// full set via PHP so none are omitted.
	if static.Lossy {
		viaPHP, phpErr := proj.ConfigViaPHP(ctx, keyDatabase)
		if phpErr == nil && viaPHP.Found {
			dbcfg = viaPHP.Value
		} else {
			note = "some dynamically-defined connections may be omitted; PHP fallback unavailable"
		}
	}

	cfgMap, ok := dbcfg.(map[string]any)
	if !ok {
		return nil, false
	}

	out := map[string]any{
		"default":     cfgMap["default"],
		"connections": maskConnections(asMap(cfgMap["connections"])),
	}
	if note != "" {
		out[keyNote] = note
	}

	return out, true
}

// connectionsFromEnv is the fallback: the active connection from .env.
func connectionsFromEnv(proj *laravel.Project) map[string]any {
	settings := dbconn.EnvSettings(proj, "")
	conn := laravel.ScalarString(settings[laravel.DriverKey])

	return map[string]any{
		"default":     conn,
		"connections": maskConnections(map[string]any{conn: settings}),
		keyNote:       "config/database.php could not be read; showing the active connection from .env.",
	}
}

// maskConnections redacts password fields in each connection map.
func maskConnections(conns map[string]any) map[string]any {
	out := make(map[string]any, len(conns))
	for name, v := range conns {
		settings, ok := v.(map[string]any)
		if !ok {
			out[name] = v

			continue
		}

		masked := make(map[string]any, len(settings))
		for k, val := range settings {
			if k == keyPassword && isNonEmptyScalar(val) {
				masked[k] = redacted
			} else {
				masked[k] = val
			}
		}

		out[name] = masked
	}

	return out
}

func dbSchema(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (toolResult, error) {
	proj, err := resolveProject(ctx, req, argString(args, "env"))
	if err != nil {
		return toolResult{}, err
	}

	sqlDB, err := dbconn.OpenPinged(ctx, proj, argString(args, laravel.ConnectionKey))
	if err != nil {
		return toolResult{}, fmt.Errorf("open the database: %w", err)
	}

	defer func() { _ = sqlDB.Close() }()

	if table := argString(args, laravel.TableKey); table != "" {
		detail, describeErr := describeTableWithPrefix(ctx, sqlDB, table)
		if describeErr != nil {
			return toolResult{}, describeErr
		}

		return jsonResult(ctx, detail), nil
	}

	tables, err := listTables(ctx, sqlDB)
	if err != nil {
		return toolResult{}, err
	}

	return jsonResult(ctx, struct {
		Driver dbconn.Driver `json:"driver"`
		Schema string        `json:"schema"`
		Prefix string        `json:"table_prefix,omitempty"`
		Tables []string      `json:"tables"`
		Count  int           `json:"count"`
	}{sqlDB.Driver, sqlDB.Schema, sqlDB.Prefix, tables, len(tables)}), nil
}

// describeTableWithPrefix describes table; for apps with a table prefix it
// retries with the prefix if the bare name matched nothing.
func describeTableWithPrefix(ctx context.Context, sqlDB *dbconn.DB, table string) (*tableDetail, error) {
	detail, err := describeTable(ctx, sqlDB, table)
	if err != nil {
		return nil, err
	}

	prefix := sqlDB.Prefix
	if prefix == "" || hasColumns(detail) || strings.HasPrefix(table, prefix) {
		return detail, nil
	}

	prefixed, err := describeTable(ctx, sqlDB, prefix+table)
	if err == nil && hasColumns(prefixed) {
		return prefixed, nil
	}

	return detail, nil
}

func hasColumns(detail *tableDetail) bool {
	return detail.Columns != nil && len(detail.Columns.Rows) > 0
}

func dbQuery(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (toolResult, error) {
	query := argString(args, "query")
	if query == "" {
		return toolResult{}, errDBQueryRequired
	}

	if ok, reason := isReadOnlyQuery(query); !ok {
		return toolErrResult("Refused: " + reason +
			". db_query only runs read-only statements " +
			"(SELECT/SHOW/EXPLAIN/DESCRIBE/WITH/PRAGMA)."), nil
	}

	proj, err := resolveProject(ctx, req, argString(args, "env"))
	if err != nil {
		return toolResult{}, err
	}

	sqlDB, err := dbconn.OpenPinged(ctx, proj, argString(args, laravel.ConnectionKey))
	if err != nil {
		return toolResult{}, fmt.Errorf("open the database: %w", err)
	}

	defer func() { _ = sqlDB.Close() }()

	res, err := queryReadOnly(ctx, sqlDB, query)
	if err != nil {
		return toolResult{}, err
	}

	truncated := false

	if len(res.Rows) > maxQueryRows {
		res.Rows = res.Rows[:maxQueryRows]
		res.Count = maxQueryRows
		truncated = true
	}

	out := jsonResult(ctx, res)
	if truncated {
		out.Content = append(
			out.Content,
			contentBlock{Type: contentText, Text: fmt.Sprintf("(truncated to first %d rows)", maxQueryRows)},
		)
	}

	return out, nil
}

// toolErrResult is an isError result carrying a message (no Go error).
func toolErrResult(msg string) toolResult {
	return toolResult{Content: []contentBlock{{Type: contentText, Text: msg}}, IsError: true}
}
