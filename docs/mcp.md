# MCP server

`laraveld mcp` is a fast, low-footprint MCP server for local Laravel
development. It consolidates and replaces
[laravel/boost](https://github.com/laravel/boost) and
[laravel-telescope-mcp](https://github.com/lucianotonet/laravel-telescope-mcp),
with no PHP package to install in your app.

- **stdio and HTTP** transports.
- **MCP roots** (and the `X-Mcp-Root` HTTP header) so one instance can serve
  many repos and worktrees.
- **Go-native** where possible: reads `.env`, `composer.lock`, `config/*.php`
  (parsed via a PHP AST, no PHP execution), log files, and talks to the database
  directly (mysql, mariadb, pgsql, sqlite). Falls back to `php` / `php artisan`
  only where the live app is unavoidable: `routes`, `artisan`, `tinker`,
  named-route `absolute_url`, and `config` / `db_connections` when a config uses
  array spreads or other dynamic code. Those run the PHP command of the app's
  `laraveld.yaml` (`php` by default, `LARAVELD_PHP` overrides it), read per
  app root and environment; while `laraveld.yaml` is invalid, a tool call on
  the app fails with its file, line and JSON pointer, and `doctor` reports it.
  `doctor` additionally runs `composer audit` when `composer` is present. Everything else, including `telescope_prune` (a direct
  `DELETE`), is pure Go.
- **Works without Telescope**: Telescope-backed tools degrade with a clear
  message; everything else keeps working.

### Client configuration

npm:

```json
{
  "mcpServers": {
    "laraveld": {
      "command": "npx",
      "args": ["-y", "@stubbedev/laraveld@latest", "mcp"]
    }
  }
}
```

Installed binary (Homebrew, Nix, Go, release archive):

```json
{
  "mcpServers": {
    "laraveld": {
      "command": "laraveld",
      "args": ["mcp"]
    }
  }
}
```

Composer writes this entry into the project's `.mcp.json` itself, with a path
relative to the project so the committed file works for every teammate who runs
`composer install`:

```json
{
  "mcpServers": {
    "laraveld": {
      "command": "vendor/stubbedev/laraveld/bin/laraveld",
      "args": ["mcp"]
    }
  }
}
```

Configurations that start `laraveld` without a command keep working: with stdin
not a terminal, as an MCP client starts it, `laraveld` serves MCP on stdio, and
a top-level `--http` / `--http-path` is a spelling of `mcp --http`.

HTTP (several repos; the client names the project per request):

```sh
laraveld mcp --http                     # 127.0.0.1:8765/mcp
laraveld mcp --http=0.0.0.0:9000 --http-path=/laravel
# then call the endpoint with the header  X-Mcp-Root: /path/to/laravel-app
```

### Tools

All tools are exposed up front. Works on any Laravel app:

- `app_info`: PHP and Laravel versions, env, installed composer packages.
- `doctor`: health check: missing `.env` / `APP_KEY`, stale config, route and event caches (which silently ignore source and `.env` edits), DB connectivity, vulnerable composer packages (`composer audit`), jobs pending while no `laraveld` worker group runs, and `laraveld.yaml` with its overlays (`env` selects `laraveld.<env>.yaml`, as for the other tools). Set `audit=false` to skip the network call.
- `profile`: per-request profiling: total time, query breakdown, slowest queries, and **N+1 detection** (statements that ran 2+ times after normalizing bound values). Reads from **Telescope** (`telescope_entries`, grouped by request), or the **Clockwork** (`storage/clockwork`) / **Debugbar** (`storage/debugbar`) storage files when present. Auto-detects the source; no app boot.
- `state`: live backend state. `kind=cache` reads a cache entry (value and TTL) or, without a `key`, store stats and sample keys; `kind=queue` reports the connection's driver and `scaling` (`autoscaled`, `fixed` or `none`), for an autoscaled one each queue's pending, reserved and delayed jobs and a sample of waiting jobs, for a failover connection each of its `connections`, and recent failed jobs, with decoded payloads. Backends: database, **redis** (built-in client, no dependency), file. Honors `env=testing`.
- `db_connections`: every configured connection (from `config/database.php`, passwords masked).
- `db_schema`: list tables, or describe one table's columns, indexes and foreign keys (honors the table prefix).
- `db_query`: **read-only** SQL (SELECT, SHOW, EXPLAIN, DESCRIBE, WITH, PRAGMA only).
  - The three `db_*` tools accept `env=testing` (or any env name) to target the **test database**: it reads `.env.<env>` instead of `.env` when it exists, with `phpunit.xml` `<env>` entries over it for `testing`, matching how Laravel resolves config under tests.
- `models`: discover Eloquent models across `app/`, `app/Modules/`, `Modules/`, `src/` (AST parse, no PHP run): table, fillable, casts, relationships.
- `logs`: application and frontend logs. `source=app` (default) tails the newest `laravel*.log` (resolved via `config/logging.php`, honoring a custom `LOG_CHANNEL` or path and daily rotation), filterable by `level`; `source=error` returns the last error-level entry; `source=browser` tails `storage/logs/browser.log`; `source=dev` tails the output of the parts `laraveld` runs (every part, each line prefixed `name | `, or one with `name`).
- `dev_status`: what `laraveld up`, `serve`, `queue`, `ws` or `run` runs for the app: each part's state (`starting`, `running`, `backoff`, `gave_up`, `stopped`), pid, port and URL, restarts and reloads with the last reason of each, and for queue groups the connection, `scaling`, the workers and, when autoscaled, pending, reserved and delayed jobs (absent for a fixed group), with `probe_error` when the last read of the backlog failed; a group on a failover connection runs as one part per connection it lists. With nothing running: `{"running": false}` and the command that starts it.
- `dev_restart`: restart parts by name (every part without `names`) and wait until they run again: a process restarts, a queue group drains its workers, a server `serve` does not run itself is reloaded.
- `routes`: `php artisan route:list`, filterable.
- `config`: read any `config/*.php` value by dotted key (native AST parse, env-resolved, **secrets redacted**); falls back to PHP when a config uses array spreads or dynamic code so nothing is omitted; omit the key to list config files.
- `absolute_url`: build a URL from `APP_URL` (path or named route).
- `artisan`: run allowlisted **read-only** artisan commands (`about`, `db:show`, `migrate:status`, `queue:failed`, `schedule:list`, `event:list`, and more).
- `docs_search`: search version-matched Laravel-ecosystem docs.
- `tinker`: execute arbitrary PHP in the app context (available when `laravel/tinker` is installed).

Requires Laravel Telescope (degrades gracefully when absent):

- `telescope`: query telemetry by type (`requests`, `queries`, `exceptions`,
  `jobs`, `mail`, `cache`, and more), with filters `slow`, `since_hours`, `tag`,
  `request_id`, and `id` (single entry).
- `telescope_prune`: delete old Telescope entries (`hours`, default 24).

### PHP syntax support

`config/*.php` and model files are parsed with a PHP 8.1 grammar (the newest
[php-parser](https://github.com/VKCOM/php-parser) implements). Files using
later syntax, such as DNF types, typed class constants, property hooks,
asymmetric visibility or the 8.5 pipe operator, still work: a config that
can't be read statically is resolved through PHP instead, and an affected model
is listed with `partial: true`.
