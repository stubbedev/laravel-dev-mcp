package app

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/dbconn"
)

const (
	telescopeDefaultLimit = 50
	telescopeMaxLimit     = 100
	// telescopeSlowQueryMs mirrors Telescope's default slow-query threshold.
	telescopeSlowQueryMs       = 100
	telescopePruneDefaultHours = 24
)

// Telescope `type` values (and friendly names) that other parts of the package
// spell the same way, named so the lookup below reads as one table.
const (
	telescopeFriendlyModels = "models"
	telescopeTypeCache      = "cache"
	telescopeTypeRedis      = "redis"
)

var (
	errTelescopeUnknownType = errors.New("unknown telescope type")
	errTelescopeUnavailable = errors.New("telescope_entries table not found")
)

// telescopeTypes maps the tool's friendly type names to Telescope's `type`
// column values.
func telescopeTypes() map[string]string {
	return map[string]string{
		"requests":              "request",
		"queries":               "query",
		"exceptions":            "exception",
		"logs":                  "log",
		"http_client":           "client_request",
		"mail":                  "mail",
		"notifications":         "notification",
		"jobs":                  "job",
		"events":                "event",
		telescopeFriendlyModels: "model",
		telescopeTypeCache:      telescopeTypeCache,
		telescopeTypeRedis:      telescopeTypeRedis,
		"schedule":              "schedule",
		"views":                 "view",
		"dumps":                 "dump",
		"commands":              "command",
		"gates":                 "gate",
		"batches":               "batch",
	}
}

type telescopeEntry struct {
	UUID      string `json:"uuid"`
	BatchID   string `json:"batch_id,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	Content   any    `json:"content"`
}

func telescope(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (toolResult, error) {
	friendly := argString(args, "type")

	etype, ok := telescopeTypes()[friendly]
	if !ok {
		return toolResult{}, fmt.Errorf("%w %q", errTelescopeUnknownType, friendly)
	}

	proj, err := resolveProject(ctx, req, liveEnv)
	if err != nil {
		return toolResult{}, err
	}

	dbConn, err := openTelescope(ctx, proj, args)
	if errors.Is(err, errTelescopeUnavailable) {
		return telescopeUnavailable(proj), nil
	}

	if err != nil {
		return toolResult{}, err
	}

	defer func() { _ = dbConn.Close() }()

	entryID := argString(args, "id")
	if entryID != "" {
		return telescopeEntryByID(ctx, dbConn, entryID)
	}

	now, err := toolNow(ctx)
	if err != nil {
		return toolResult{}, err
	}

	query, qargs := buildTelescopeQuery(etype, args, appTime(proj, now))

	res, err := queryRows(ctx, dbConn, dbConn.Driver.Rebind(query), qargs...)
	if err != nil {
		return toolResult{}, err
	}

	entries := filterTelescopeEntries(res.Rows, telescopeEntryFilter(etype, args))
	if len(entries) == 0 {
		return textResult(fmt.Sprintf("No Telescope %s entries found.", friendly)), nil
	}

	return jsonResult(ctx, entries), nil
}

func telescopeEntryByID(ctx context.Context, dbConn *dbconn.DB, entryID string) (toolResult, error) {
	res, err := queryRows(
		ctx,
		dbConn,
		dbConn.Driver.Rebind("SELECT uuid, batch_id, content, created_at FROM telescope_entries WHERE uuid = ?"),
		entryID,
	)
	if err != nil {
		return toolResult{}, err
	}

	if len(res.Rows) == 0 {
		return textResult("No Telescope entry with uuid " + entryID), nil
	}

	return jsonResult(ctx, rowToEntry(res.Rows[0])), nil
}

// telescopeEntryFilter picks which listed entries to keep: only slow ones for
// queries with slow=true, else all.
func telescopeEntryFilter(etype string, args map[string]any) func(telescopeEntry) bool {
	if etype == "query" && argBool(args, "slow") {
		return func(entry telescopeEntry) bool { return isSlowQuery(entry.Content) }
	}

	return func(telescopeEntry) bool { return true }
}

// filterTelescopeEntries decodes rows into entries, keeping those keep accepts.
func filterTelescopeEntries(rows [][]any, keep func(telescopeEntry) bool) []telescopeEntry {
	entries := make([]telescopeEntry, 0, len(rows))
	for _, row := range rows {
		entry := rowToEntry(row)
		if !keep(entry) {
			continue
		}

		entries = append(entries, entry)
	}

	return entries
}

// telescopeTimeLayout is how created_at is compared: Laravel's datetime format.
const telescopeTimeLayout = time.DateTime

// appTime is now in the app's configured timezone (app.timezone), which is
// the zone Laravel stamps created_at columns in.
func appTime(p *laravel.Project, now time.Time) time.Time {
	loc, err := time.LoadLocation(p.ConfigStringOr("app.timezone", "UTC"))
	if err != nil {
		return now.UTC()
	}

	return now.In(loc)
}

// buildTelescopeQuery assembles the list query + args for an entry type and the
// optional filters (request_id, since_hours, tag, limit). now anchors
// since_hours, in the zone created_at is stored in.
func buildTelescopeQuery(etype string, args map[string]any, now time.Time) (string, []any) {
	query := "SELECT uuid, batch_id, content, created_at FROM telescope_entries WHERE type = ?"
	qargs := []any{etype}

	if rid := argString(args, "request_id"); rid != "" {
		query += " AND batch_id = ?"

		qargs = append(qargs, rid)
	}

	if hours := argInt(args, "since_hours"); hours > 0 {
		cutoff := now.Add(-time.Duration(hours) * time.Hour).Format(telescopeTimeLayout)
		query += " AND created_at >= ?"

		qargs = append(qargs, cutoff)
	}

	if tag := argString(args, "tag"); tag != "" {
		query += " AND uuid IN (SELECT entry_uuid FROM telescope_entries_tags WHERE tag = ?)"

		qargs = append(qargs, tag)
	}

	query += " ORDER BY sequence DESC LIMIT ?"

	return query, append(qargs, argClampInt(args, "limit", telescopeDefaultLimit, telescopeMaxLimit))
}

// openTelescope opens the database Telescope writes to, as the connection
// argument or config/telescope.php name it. It returns an error wrapping
// errTelescopeUnavailable when that database has no telescope_entries table.
func openTelescope(ctx context.Context, proj *laravel.Project, args map[string]any) (*dbconn.DB, error) {
	dbConn, err := dbconn.OpenPinged(ctx, proj, telescopeConn(proj, args))
	if err != nil {
		return nil, fmt.Errorf("open the telescope database: %w", err)
	}

	var one int

	err = dbConn.QueryRowContext(ctx, "SELECT 1 FROM telescope_entries LIMIT 1").Scan(&one)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, errors.Join(fmt.Errorf("%w: %w", errTelescopeUnavailable, err), dbConn.Close())
	}

	return dbConn, nil
}

func telescopeUnavailable(p *laravel.Project) toolResult {
	msg := "Telescope is not available: the telescope_entries table was not found. "
	if p.HasPackage(laravel.TelescopePackage) {
		msg += laravel.TelescopePackage + " is installed — run `php artisan migrate` and ensure TELESCOPE_ENABLED is on " +
			"and the storage driver is 'database'."
	} else {
		msg += laravel.TelescopePackage + " is not installed. Install it (composer require " +
			laravel.TelescopePackage + ") to use this tool. The other tools (db_query, logs, etc.) work without it."
	}

	return textResult(msg)
}

func rowToEntry(row []any) telescopeEntry {
	batchID := ""
	if row[1] != nil {
		batchID = fmt.Sprint(row[1])
	}

	return telescopeEntry{
		UUID:      fmt.Sprint(row[0]),
		BatchID:   batchID,
		CreatedAt: fmt.Sprint(row[3]),
		Content:   decodeTelescopeContent(fmt.Sprint(row[2])),
	}
}

// decodeTelescopeContent returns the entry's JSON content decoded, or the raw
// string when it isn't valid JSON (nil when empty).
func decodeTelescopeContent(raw string) any {
	if raw == "" {
		return nil
	}

	var decoded any
	if json.Unmarshal([]byte(raw), &decoded) == nil {
		return decoded
	}

	return raw
}

// isSlowQuery reports whether a decoded query entry content is slow (>100ms),
// using Telescope's own `slow` flag when present, else the `time` field.
func isSlowQuery(content any) bool {
	entry, ok := content.(map[string]any)
	if !ok {
		return false
	}

	if slow, ok := entry["slow"].(bool); ok && slow {
		return true
	}

	return asFloat(entry["time"]) > telescopeSlowQueryMs
}

// telescopeConn resolves which DB connection holds Telescope's entries: the
// explicit arg, else config/telescope.php's storage connection (null = default).
func telescopeConn(p *laravel.Project, args map[string]any) string {
	configured, _ := p.LookupConfigString("telescope.storage.database.connection")

	return cmp.Or(argString(args, laravel.ConnectionKey), configured)
}

func telescopePrune(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (toolResult, error) {
	proj, err := resolveProject(ctx, req, liveEnv)
	if err != nil {
		return toolResult{}, err
	}

	dbConn, err := openTelescope(ctx, proj, args)
	if errors.Is(err, errTelescopeUnavailable) {
		return telescopeUnavailable(proj), nil
	}

	if err != nil {
		return toolResult{}, err
	}

	defer func() { _ = dbConn.Close() }()

	hours := argClampInt(args, "hours", telescopePruneDefaultHours, 0)

	now, err := toolNow(ctx)
	if err != nil {
		return toolResult{}, err
	}

	cutoff := appTime(proj, now).Add(-time.Duration(hours) * time.Hour).Format(telescopeTimeLayout)
	// telescope_entries_tags has an ON DELETE CASCADE FK on entry_uuid, so
	// deleting the entries clears their tags too.
	res, err := dbConn.ExecContext(
		ctx,
		dbConn.Driver.Rebind("DELETE FROM telescope_entries WHERE created_at < ?"),
		cutoff,
	)
	if err != nil {
		return toolResult{}, fmt.Errorf("pruning telescope entries: %w", err)
	}

	pruned, _ := res.RowsAffected()

	return textResult(fmt.Sprintf("Pruned %d Telescope entries older than %d hours.", pruned, hours)), nil
}
