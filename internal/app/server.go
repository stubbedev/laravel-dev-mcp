// Package app implements laraveld: an MCP server exposing a local
// Laravel app's packages, database, routes, config, logs, and Telescope
// telemetry as tools.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/clock"
)

// Transport is how RunMCP talks to its clients: Stdio or HTTP.
type Transport interface {
	serve(ctx context.Context, tools toolServer) error
}

// toolServer serves the tool calls of every session: the registry and the
// environment every call shares.
type toolServer struct {
	env   toolEnv
	tools *toolRegistry
}

// Stdio serves one MCP session over a pair of streams, normally the process's
// stdin and stdout. In is closed when the session ends, which also unblocks a
// pending read on shutdown; Out is left open. Once In ends, the session lasts
// until every request read has been answered.
type Stdio struct {
	In  io.ReadCloser
	Out io.Writer
}

func (s Stdio) serve(ctx context.Context, tools toolServer) error {
	transport := drainingTransport{
		io:    &mcp.IOTransport{Reader: s.In, Writer: unclosedWriter{s.Out}, MaxLineLength: 0},
		clock: clock.System{},
		drain: stdioDrain,
	}

	err := tools.newServer().Run(ctx, transport)
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("stdio MCP session: %w", err)
	}

	return nil
}

type unclosedWriter struct{ io.Writer }

func (unclosedWriter) Close() error { return nil }

// RunMCP serves the MCP tools over transport until ctx is done or, on stdio,
// the client goes away. Both are a clean end and return nil.
func RunMCP(ctx context.Context, transport Transport) error {
	tools, err := loadTools()
	if err != nil {
		return fmt.Errorf("load the MCP tools: %w", err)
	}

	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	return transport.serve(ctx, toolServer{env: newToolEnv(cfg), tools: tools})
}

// toolCallTimeout caps total wall-clock for one tool call (a php boot can be
// slow on a cold app).
const toolCallTimeout = 60 * time.Second

var errUnknownTool = errors.New("unknown tool")

// dispatchCall validates, formats, and routes one tools/call.
func (s toolServer) dispatchCall(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, toolCallTimeout)
	defer cancel()

	rawArgs := map[string]any{}
	if len(req.Params.Arguments) > 0 {
		err := json.Unmarshal(req.Params.Arguments, &rawArgs)
		if err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}

	if validator := s.tools.validators[req.Params.Name]; validator != nil {
		err := validator.Validate(rawArgs)
		if err != nil {
			return toolErr("Invalid arguments: " + err.Error()), nil
		}
	}

	ctx = ctxWithToolEnv(ctxWithFormat(ctx, pickFormat(rawArgs)), s.env)

	result, err := s.tools.run(ctx, req, rawArgs)
	if err != nil {
		if errors.Is(err, errUnknownTool) {
			return nil, fmt.Errorf("%w: %s", errUnknownTool, req.Params.Name)
		}

		return toolErr("Error: " + err.Error()), nil
	}

	return toCallResult(capResult(result)), nil
}

func toolErr(msg string) *mcp.CallToolResult {
	return toCallResult(toolErrResult(msg))
}

func toCallResult(result toolResult) *mcp.CallToolResult {
	out := &mcp.CallToolResult{
		Meta:              nil,
		Content:           nil,
		StructuredContent: nil,
		IsError:           result.IsError,
		InputRequests:     nil,
		RequestState:      "",
	}
	for _, block := range result.Content {
		out.Content = append(out.Content, &mcp.TextContent{Text: block.Text, Meta: nil, Annotations: nil})
	}

	return out
}

func pickFormat(args map[string]any) string {
	format := strings.ToLower(argString(args, "format"))
	if format == formatJSON || format == formatTOON {
		return format
	}

	return formatTOON
}

// Tool names that also appear elsewhere in the package as plain words.
const (
	toolConfig = "config"
	toolModels = "models"
)

// toolHandler serves one tool. Each handler resolves the Laravel project from
// the request roots itself.
type toolHandler func(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (toolResult, error)

// toolHandlers maps every tool name in tools.json to its handler.
func toolHandlers() map[string]toolHandler {
	return map[string]toolHandler{
		"app_info": func(ctx context.Context, req *mcp.CallToolRequest, _ map[string]any) (toolResult, error) {
			return appInfo(ctx, req)
		},
		"db_connections":  dbConnections,
		"db_schema":       dbSchema,
		"db_query":        dbQuery,
		"logs":            logs,
		"routes":          routes,
		toolConfig:        configValue,
		"absolute_url":    absoluteURL,
		"docs_search":     docsSearch,
		"tinker":          tinker,
		"artisan":         artisan,
		toolModels:        models,
		"doctor":          doctor,
		"profile":         profile,
		"state":           state,
		sourceTelescope:   telescope,
		"telescope_prune": telescopePrune,
		"dev_status":      devStatus,
		"dev_restart":     devRestart,
	}
}

// run dispatches one tools/call to its handler.
func (reg *toolRegistry) run(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (toolResult, error) {
	handler, ok := reg.handlers[req.Params.Name]
	if !ok {
		return toolResult{}, errUnknownTool
	}

	return handler(ctx, req, args)
}

// serverInstructions is the MCP initialize instructions text: one line per
// entry, each newline-terminated.
const serverInstructions = "# laraveld\n" +
	"\n" +
	"Local Laravel development tooling. Inspect a Laravel app's packages, database, routes, config, logs, " +
	"and (when installed) Telescope telemetry. Prefer these tools over shelling out to `php artisan`, " +
	"`mysql`, or reading files by hand.\n" +
	"\n" +
	"## Project root\n" +
	"- Every tool operates on one Laravel app, resolved from the MCP workspace root (or the `X-Mcp-Root` " +
	"HTTP header), falling back to the working directory. Over HTTP, set `X-Mcp-Root` per request to " +
	"target different repos/worktrees from a single server.\n" +
	"\n" +
	"## Tools\n" +
	"- `doctor` — health-check: missing .env/APP_KEY, stale config/route/event caches, DB connectivity, " +
	"vulnerable composer packages.\n" +
	"- `profile` — per-request profiling from Clockwork/Debugbar: timing, query breakdown, slowest queries, " +
	"N+1 detection.\n" +
	"- `state` — live cache entries and queue/failed jobs (`kind=cache|queue`; database / redis / file " +
	"backends).\n" +
	"- `app_info` — PHP/Laravel versions and installed composer packages.\n" +
	"- `db_connections` / `db_schema` / `db_query` — inspect the database directly (read-only SQL).\n" +
	"- `models` — discover Eloquent models (table, fillable, casts, relationships) across app/, Modules/, " +
	"src/.\n" +
	"- `logs` — application + frontend logs (`source=app|error|browser`), and the output of the parts " +
	"`laraveld up` runs (`source=dev`, `name`).\n" +
	"- `dev_status` / `dev_restart` — what `laraveld up`, `serve`, `queue`, `ws` or `run` runs for the app " +
	"and in which state, with ports, pids and queue backlogs; restart parts and wait until they run again.\n" +
	"- `routes` / `config` / `absolute_url` — route, config (secrets redacted), and URL introspection.\n" +
	"- `artisan` — run allowlisted read-only artisan commands (about, db:show, migrate:status, " +
	"queue:failed, …).\n" +
	"- `docs_search` — search version-matched Laravel-ecosystem docs.\n" +
	"- `telescope` — query Telescope telemetry (requests, queries, exceptions, jobs, …) when Telescope is " +
	"installed; degrades cleanly when it is not. `telescope_prune` clears old entries.\n" +
	"- `tinker` — execute arbitrary PHP in the app context when laravel/tinker is installed; degrades " +
	"cleanly when it is not.\n" +
	"\n" +
	"## Notes\n" +
	"- `db_query` is read-only (SELECT/SHOW/EXPLAIN/DESCRIBE only).\n" +
	"- For historical \"what ran\" data (past queries, exceptions, jobs) use `telescope`; for live state " +
	"use `db_query`/`db_schema`.\n"
