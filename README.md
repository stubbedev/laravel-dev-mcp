# laraveld

A dev CLI for Laravel apps: `serve` with reload on change, autoscaled `queue`
workers that idle at zero, the `ws` websocket server, and `up` to run all of it
in one command. The same binary is an [MCP](https://modelcontextprotocol.io)
server (`laraveld mcp`) that lets an agent inspect the app and the running stack.

## Install

Every channel installs one binary, `laraveld`, which is both the CLI and the
MCP server.

npm (auto-updating: `@latest` always fetches the newest release binary):

```sh
npx -y @stubbedev/laraveld@latest up
npm install -g @stubbedev/laraveld    # then: laraveld up
```

Composer (no Node at runtime, handy when the host already has PHP):

```sh
composer require --dev stubbedev/laraveld
vendor/bin/laraveld up
```

Homebrew:

```sh
brew install stubbedev/tap/laraveld
```

Nix (binary cache at `xilos.dev`):

```sh
nix run github:stubbedev/laraveld -- up
nix profile install github:stubbedev/laraveld
```

Go:

```sh
go install github.com/stubbedev/laraveld@latest
```

Release archives: every [GitHub release](https://github.com/stubbedev/laraveld/releases)
has `laraveld-<version>-<os>-<arch>.tar.gz` for linux amd64/arm64 and darwin
arm64, with a `checksums.txt`.

The npm package is a thin launcher that downloads the prebuilt binary for your
platform on install, or on first run if the install-time download was skipped.
The Composer package is a plugin that downloads it on `composer install` and
`update`, and registers `laraveld mcp` in the project's `.mcp.json` (see
[MCP](#mcp)); Composer prompts once to trust the plugin, or pre-approve it with
`composer config allow-plugins.stubbedev/laraveld true`. Both download each
release's binary once per user, verify it against the release's
`checksums.txt`, keep it in `$XDG_CACHE_HOME/laraveld/<version>/` (by default
`~/.cache` on Linux, `~/Library/Caches` on macOS) and hardlink it into every
install, or copy it where the install is on another filesystem. Delete old
version directories to reclaim their space. `LARAVELD_SKIP_DOWNLOAD=1` skips the
download (and, for Composer, the `.mcp.json` write); `vendor/bin/laraveld`
then fetches the binary on first run, as it does after an offline install. The
Composer package needs Composer 2.2 or newer.

Shell completions: the Homebrew formula and the Nix package install bash, zsh
and fish completions. For other installs, generate them with
`laraveld completion <shell>`:

```sh
laraveld completion bash > ~/.local/share/bash-completion/completions/laraveld
laraveld completion zsh  > "${fpath[1]}/_laraveld"
laraveld completion fish > ~/.config/fish/completions/laraveld.fish
```

## Quick start

```sh
cd ~/code/shop
laraveld up
```

`up` runs the web server, a queue worker group per configured group, the
websocket server when the app has one, the Vite dev server, and the extra
processes of `laraveld.yaml`, each prefixed with its name. Edit a file and the
part that needs it reloads or restarts. Ctrl-C stops everything.

From another shell:

```sh
laraveld status            # what runs, on which port, restarts and why
laraveld logs serve -f     # follow one part's output
laraveld restart queue:default
laraveld stop
```

Nothing has to be configured: every command detects what the app uses from
`composer.lock`, `.env`, `config/*.php` (read statically, without booting PHP)
and the lockfiles. [`laraveld.yaml`](#laraveldyaml) covers what detection
cannot know.

Every command acts on the Laravel app at or above the working directory (the
nearest directory with an `artisan` file), or the one `-C <dir>` names. `--env
<name>` reads `.env.<name>` instead of `.env` when it exists, as `artisan --env`
does, else the file `$APP_ENV` selects the same way, with `phpunit.xml`'s
`<env>` entries over it for `testing`.
[`docs/cli.md`](docs/cli.md) is the full reference of every command and flag,
generated from the code by `laraveld help --markdown`.

## Commands

### serve

Runs the app's web server as its own process group and reacts to changes the
way the server needs.

| Server | Picked by `--server auto` when | Port from | Code change | `.env` or `composer.lock` change |
|---|---|---|---|---|
| `command` | `serve.run` (or only `serve.reload`) is set in `laraveld.yaml` | `$PORT` | restart | restart |
| `octane` | `laravel/octane` is in `composer.lock` | `config('octane.port')`, `OCTANE_PORT` | Swoole, RoadRunner: `octane:reload`; FrankenPHP: restart | restart |
| `frankenphp` | the app has a `Caddyfile`, or `frankenphp` is on `PATH` | `SERVER_PORT` | nothing | restart |
| `artisan` | otherwise (`php artisan serve`) | `SERVER_PORT` | nothing | nothing (it restarts itself) |

Octane's server is `config('octane.server')`, else `OCTANE_SERVER`, else
Octane's default, RoadRunner. The port is `--port`, else `$PORT`, else the
server's config or `.env` key above, else 8000; the host is `--host`, else
Octane's `config('octane.host')`, else `OCTANE_HOST`, else `127.0.0.1`. The
port is checked before the server starts, and a port in use fails with exit 1
instead of the server's own error. `--on-change auto|restart|reload|none` (or
`serve.on_change`) overrides the reaction to a code change. With `serve.reload`
and no `serve.run`, `serve` runs no server and only runs that command on change,
for a server it does not own such as php-fpm.

```sh
laraveld serve
laraveld serve --port 8080 --workers 4
laraveld serve -- --log-level=debug        # extra arguments go to the server
```

**Octane on FrankenPHP restarts instead of reloading.** An in-process worker
reload can hang behind a long streamed response, so a code change restarts the
whole server by default, which takes longer but never hangs. To reload instead,
run `laraveld serve --on-change reload`, or set `"serve": {"on_change": "reload"}`
in `laraveld.yaml`.

### queue

Runs `queue:work` workers per queue group, as many as the backlog needs and
none while idle: one worker per `jobs_per_worker` pending jobs, between `min`
and `max`, scaled down only after `cooldown` polls below the current size. The
backlog is read from the queue's store directly, for the `redis`, `database`,
`beanstalkd` and `sqs` drivers. For `beanstalkd` it is `stats-tube` of each
queue's tube (ready jobs are pending, reserved and delayed jobs as beanstalkd
counts them), on the connection's `host` and `port` (default 11300). For `sqs`
it is GetQueueAttributes of each queue's URL, built as Laravel's `SqsQueue`
does (`prefix`, the queue, `suffix`; a queue given as a URL as it is): the
approximate visible messages are pending, those in flight reserved and those
not due yet delayed. Credentials are resolved as Laravel's `SqsConnector`
does: the `credentials` provider (`ecs`, `instance`), else `key` and `secret`
(with `token`), else the AWS SDK's default chain, which sees the app's
`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`,
`AWS_PROFILE` (or the connection's `profile`), `AWS_CONFIG_FILE` and
`AWS_SHARED_CREDENTIALS_FILE` from its `.env`. The region is the connection's
`region`, else the app's `AWS_REGION`, else the SDK's; `endpoint` points the
client at an emulator such as ElasticMQ or LocalStack.

**Other drivers run fixed workers.** On a driver laraveld has no probe for (a
package's, such as RabbitMQ's), each group runs its `min` workers, at least
one, with no autoscaling and no wake. A worker that exits is replaced, and a
code change still drains every worker and starts fresh ones. `queue` says so once at start; the group's status events (and
`status`, `dev_status` and the `state` tool) show `"scaling": "fixed"`, with no
pending, reserved or delayed counts. `max`, `jobs_per_worker`, `poll` and
`cooldown` have no effect there: a group that sets them gets a warning naming
them, not an error.

**A failover connection runs workers on each connection it lists.** Laravel's
`failover` driver pushes a job to the first connection in its `connections`
that takes it, and `queue:work failover` pops only from the first, so jobs
that failed over would wait forever. laraveld instead runs every group on
each listed connection, as that connection's driver allows (autoscaled, fixed,
or none for `sync` and the like), with workers started as `queue:work
<connection>`; a group without `queues` listens on that connection's own
default queue. Each runs as the part `queue:<group>:<connection>` (`--only
queue:<group>` still selects all of them), so `status` shows the expansion,
and `laraveld config` lists it under `queue.routes`. A connection listed twice
runs once; a loop of failover connections is an error.

**Some drivers need no worker.** `sync` runs each job as it is pushed, `null`
discards it, `deferred` runs it after the response is sent and `background` in
a PHP process started after the response. On such a connection (or one named
`null`, which Laravel resolves to the `null` driver without config) `up` plans
no queue part, `queue` exits 1 saying why, and doctor's backlog check reports
that no worker is needed.

Without group names it runs every group of `laraveld.yaml`, or one group
`default` on the connection's default queue. Every group setting is a flag
too, its key with `-` for `_` (`--queues`, `--jobs-per-worker`, `--max-time`,
…); any of them defines one ad-hoc group instead, with the settings it does
not give at their defaults, so a one-off run needs no `laraveld.yaml`. A code
change drains every
worker: each finishes its current job and a fresh one takes over. SIGTERM sends
SIGTERM to every worker, waits `--grace` (30s) and kills what is left.

```sh
laraveld queue
laraveld queue default mail
laraveld queue --queues high,default --max 3
laraveld queue --queues transcode --timeout 1h --memory 512
```

**Horizon's supervisors become queue groups.** When `laravel/horizon` is in
`composer.lock` and `laraveld.yaml` defines no `queue.groups`, every
supervisor of `config/horizon.php`, merged over
`vendor/laravel/horizon/config/horizon.php` as Horizon's service provider
merges it (that file alone when the config is not published), for the app's
environment (`app.env`) is a
group of the same name: `environments.<env>` merged over `defaults` as Horizon
merges them, or `defaults` alone when no environment matches (Horizon itself
starts nothing then). An environment key may be a `*` pattern; the exact key
wins, and two matching patterns are an error. The file is read statically, without booting the app.
`queue` becomes `queues`, `maxProcesses` `max`, `minProcesses` `min`, and
`memory`, `tries`, `timeout`, `sleep` and `maxTime` keep their meaning
(`processes`, `max_processes` and the other snake_case spellings Horizon
accepts work too); a supervisor's `connection` is the queue connection unless
`queue.connection` sets one. A key a supervisor leaves out keeps laraveld's
default, so `minProcesses` is 0 rather than Horizon's 1 and idle groups still
scale to zero. A supervisor with `maxProcesses` 0 is skipped, as Horizon skips
it. Everything else is ignored: `balance`, `autoScalingStrategy`,
`balanceMaxShift` and `balanceCooldown` (laraveld scales each group on its own
backlog with `jobs_per_worker` and `cooldown`), `maxJobs`, `rest`, `backoff`,
`nice`, `force` and `workersName`. Supervisors on more than one connection are
an error, since one `queue` runs one connection; define `queue.groups` then.
The error fails only `queue`, the queue parts of `up` (`up --except queue`
still runs) and doctor's backlog check; `serve`, `ws` and `run` are unaffected,
and `laraveld config` shows it under `queue.error`.
Without either file the default group applies. `laraveld config`
shows the derived groups with `detected_from` naming the files they came
from; any
`queue.groups` in `laraveld.yaml` replace them all.

**Redis wakes idle groups at once.** With the `redis` driver, `queue` subscribes
to the keyspace notifications of the queue keys, so a push starts the first
worker within a fraction of a second instead of at the next poll; idle groups
then read their backlog only every 30 seconds, as a safety net. For that it
reads `notify-keyspace-events` with `CONFIG GET` and, when `K`, `l` or `z` is
missing, adds them with `CONFIG SET` (keeping the flags already set). This
changes the running server's configuration, not `redis.conf`, and only while
laraveld needs it: each laraveld that turns the flags on records the value it
found in a claim under `$XDG_STATE_HOME/laraveld/claims/<run_id>/`, named by
the `run_id` that `INFO server` reports, so `localhost` and `127.0.0.1` count
as one server, and on a clean exit the last laraveld still claiming that
server sets `notify-keyspace-events` back to that value, as long as it still
holds what laraveld set. If someone else changed it meanwhile, laraveld leaves
it as they set it and says so. The claim of a laraveld that crashed is taken
over by the next one to use the server, whose clean exit restores the value; a
claim records when its laraveld started, so a later process that reuses the
pid does not keep it alive. A server's claim directory is removed once no
laraveld claims it, and a server restarted since it was claimed has lost the
setting anyway: its claim is dropped. Where `CONFIG` or `INFO` is refused
(managed Redis, ACLs), `queue` prints one line naming the setting to enable
and polls instead. `--no-wake`, or `"queue": {"wake": false}`, turns it off
and leaves the server's configuration alone. The `database` driver always
polls.

**Redis Cluster works too.** When the queue's redis connection is not under
`database.redis` but under `database.redis.clusters` (a list of seed nodes,
optionally with their own `options`), as Laravel resolves it, laraveld learns
the slot layout with `CLUSTER SLOTS`, follows `MOVED` and `ASK` redirects, and
reads the backlog with one `MULTI`/`EXEC` per hash slot, pipelined per primary;
name queues with a hash tag such as `{default}`, as Laravel's own cluster
support requires, to keep a queue's keys in one slot. The wake subscribes to,
and claims `notify-keyspace-events` on, every primary, since keyspace
notifications are node-local. With PhpRedis the credentials are
`options.password` (a password or a `[username, password]` pair); with Predis
the nodes' own, and only with `options.cluster` set to `redis`: Predis's
client-side sharding is refused with an error.

**Redis connections are read as Laravel reads them.** A connection's `url`
(`redis://user:password@host:port/database?prefix=...`) is parsed over its
other settings, a unix socket is reached through `scheme: unix` with `path`
(Predis) or a `host` that is a socket path (PhpRedis), and the key prefix is
the connection's `prefix`, else its own `options.prefix`, else
`database.redis.options.prefix`; for a cluster, its merged `options`. PhpRedis
ignores a prefix PHP counts as empty, such as `"0"`; Predis does not. A
configured connection takes nothing from the `REDIS_*` variables its config
does not read itself; they name the server only when the app configures no
such connection. laraveld connects over plain TCP or a unix socket only: a
`tls` or `rediss` connection, or a PhpRedis stream `context`, is refused with
an error.

**FrankenPHP as worker binary needs `GODEBUG=asyncpreemptoff=1`.** With
`queue.worker` (or `php`, or `LARAVELD_PHP`) set to a `frankenphp` command such
as `["frankenphp", "php-cli", "artisan"]`, Go's preemption signals keep waking
the thread parked in PHP, and an idle worker burns a whole core. `queue` adds
`asyncpreemptoff=1` to `GODEBUG` for every worker whose command is `frankenphp`,
unless `GODEBUG` already sets `asyncpreemptoff`. If you start FrankenPHP workers
yourself and see one at 100% CPU while idle, set
`GODEBUG=asyncpreemptoff=1` on them.

### ws

Runs the app's websocket server and restarts it on every code, `.env` or
dependency change, and after a crash with a growing delay; connected clients
reconnect by themselves. The server is `ws.run` from `laraveld.yaml`, with
`{host}` and `{port}` replaced and the port in `$PORT`, else Laravel Reverb
(`php artisan reverb:start`) when `laravel/reverb` is installed. For Reverb,
the host is `--host`, else `reverb.servers.reverb.host` from a published
`config/reverb.php`, else `REVERB_SERVER_HOST`, else `127.0.0.1`: the
`0.0.0.0` default of Reverb's own package config never makes laraveld listen
on every interface. The port is `--port`, else `$PORT`, else
`reverb.servers.reverb.port` (`config/reverb.php` over the package's config),
else `REVERB_SERVER_PORT`, else 8080. `ws.run` reads only the environment
keys. Both set where the server listens, not `REVERB_PORT`, which clients
connect to.

```sh
laraveld ws
laraveld ws --port 6001 --debug
```

### run

Keeps any command running in the app's root: restarts it when the app's files
change, and after a crash with a growing delay; after repeated crashes it waits
for the next change (or, with `--no-watch`, exits 1).

```sh
laraveld run -- php artisan schedule:work
laraveld run -- php artisan horizon
laraveld run --watch app --watch config -- php artisan app:consume-events
```

### up

Runs every part of the stack at once, each as its own command would:

- `serve`;
- `queue:<group>` per queue group, unless the queue connection is unset or its
  driver runs no worker (`sync`, `null`, `deferred`, `background`); on a
  `failover` connection, `queue:<group>:<connection>` per listed connection
  that runs workers;
- `ws` when the app has a websocket server;
- each entry of `processes` in `laraveld.yaml`;
- `vite`: the `package.json` `dev` script with the package manager of the
  lockfile (npm, pnpm, yarn or bun), unless `processes.vite` replaces it.

Every port is resolved before anything starts, and two parts on one port is an
error. A part that gives up stays down until its next change while the others
keep running. One file watcher serves every part.

```sh
laraveld up
laraveld up --except vite
laraveld up --only serve,queue
```

Each part runs in one command per app: either `up` or the part's own command. A
second command for a running part exits 1.

### status, logs, restart, stop

These talk to whatever `up`, `serve`, `queue`, `ws` or `run` runs for the app,
from any shell. Each command keeps its state file, its parts' logs and a lock
per part in `$XDG_STATE_HOME/laraveld/<app>-<hash>/` (default
`~/.local/state`), and its control socket in
`/tmp/laraveld-<uid>/<hash>/`, which stays within the unix socket path limit
however deep the state directory is. `/tmp/laraveld-<uid>` is created with mode
0700, and every command refuses it unless it is a real directory (not a
symlink) owned by you with mode 0700.

- `status` shows every part: its state (`starting`, `running`, `backoff`,
  `gave_up`, `stopped`), pid or workers, port, restarts, reloads and the reason
  of the last restart or reload. It exits 0 when every part runs, 1 when one
  does not and 4 when nothing runs. `--wait` first waits until every part runs
  and every listening part accepts connections, and exits 5 after `--timeout`
  (1m).
- `logs [name]` shows the newest output of one part, or of every part prefixed
  with its name; each part keeps its newest 2 MiB. `-f` follows, `-n` sets the
  number of lines.
- `restart [name...]` restarts parts (every part without names) and waits until
  they run again: a process is stopped and started, a queue group drains its
  workers, a server `serve` does not run itself is reloaded.
- `stop` asks every command running parts of the app to shut down as SIGTERM
  would, and waits until each has exited.

```sh
laraveld status
laraveld logs queue:default -n 20
laraveld restart serve
laraveld -C ../shop stop
```

### config

Prints the configuration every command runs with as JSON: `laraveld.yaml` and
its overlays merged over the defaults, the server `serve` and `ws` would pick
and what decided it, the resolved ports, the queue connections the queue's
jobs run on (`queue.routes`: itself, or each connection of a `failover`
connection), the queue groups derived from
`config/horizon.php` (or Horizon's own config when it is not published) and
the files read. Nothing is
started. `--check` only validates the files and exits 0, or 2 with the file,
line, column and JSON pointer of the first error; `--schema` prints the JSON
schema that editors validate `laraveld.yaml` against through its
[modeline](#laraveldyaml).

```sh
laraveld config
laraveld config --env testing
laraveld config --check
```

## Scripting

Results go to stdout; status lines, lifecycle events and errors go to stderr,
prefixed `laraveld: `. Colour is used only on a terminal and with `NO_COLOR`
unset; `--plain` turns it off, and is the default when stdout is not a terminal.
`-q` drops the status lines.

With `--json`, a result is one JSON document on stdout, a long-running command
prints one JSON object per lifecycle event on stdout (its children's output
goes to stderr; a server reloaded in place adds `reloaded` and `reload_failed`
events with the changed `paths` and the `reload_error`), and an error is
`{"error": {"code": "...", "message": "..."}}` on stderr. The exit codes and
their `--json` error codes are listed under [Exit codes](docs/cli.md#exit-codes)
in the reference.

```sh
# The URL serve listens on.
laraveld status --json | jq -r '.commands[].parts[] | select(.name == "serve") | .url'

# Start the stack, wait until it accepts connections, run the browser tests.
laraveld up & laraveld status --wait && npx playwright test

# Validate laraveld.yaml in CI.
laraveld config --check
```

## Under a process manager

Every command runs in the foreground, stops its whole process group cleanly on
SIGTERM and exits 0, and gives every child `LARAVELD=1` in its environment.
`serve` and `ws` take their port from `$PORT` when `--port` is not given, and
hand it to a `serve.run` or `ws.run` command in `$PORT` too. Give `queue` a stop timeout above its `--grace`
(30s by default), since a worker may be mid-job.

A Procfile (foreman, honcho, overmind), one line per part instead of `up`:

```procfile
web: laraveld serve
queue: laraveld queue
ws: laraveld ws
vite: npm run dev
```

A systemd user unit, `~/.config/systemd/user/shop.service`:

```ini
[Unit]
Description=shop: laraveld up

[Service]
WorkingDirectory=%h/code/shop
ExecStart=%h/.local/bin/laraveld up --plain
KillSignal=SIGTERM
TimeoutStopSec=45
Restart=on-failure

[Install]
WantedBy=default.target
```

An on-demand supervisor that starts the app when a request arrives and stops
it when idle (such as [treeman](https://github.com/stubbedev/treeman/issues/299))
needs nothing more: give it `laraveld serve` as the command, the port in
`$PORT`, and stop it with SIGTERM; `laraveld status --wait` tells it when the
server accepts connections.

## MCP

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
- `dev_status`: what `laraveld up`, `serve`, `queue`, `ws` or `run` runs for the app: each part's state (`starting`, `running`, `backoff`, `gave_up`, `stopped`), pid, port and URL, restarts and reloads with the last reason of each, and for queue groups the connection, `scaling`, the workers and, when autoscaled, pending, reserved and delayed jobs (absent for a fixed group); a group on a failover connection runs as one part per connection it lists. With nothing running: `{"running": false}` and the command that starts it.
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

## Reference

### laraveld.yaml

Optional, in the app root; every key has a default. Durations are Go
durations (`5s`, `1m30s`); a queue group's `timeout`, `sleep` and `max_time`
are passed to `queue:work` in seconds and take whole seconds only. A command is a list of strings, or a string split
into words with single quotes, double quotes and backslash escapes honoured; no
shell is involved either way. Only plain YAML is read: anchors, aliases, merge
keys, non-string keys, tags other than the core ones and more than one document
are refused. `on`, `off`, `yes` and `no` are strings; booleans are `true` and
`false`.

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/stubbedev/laraveld/master/schemas/laraveld.schema.json
php: php
serve:
  server: octane
  workers: 4
  on_change: reload
queue:
  connection: redis
  groups:
    default:
      queues: [high, default]
      max: 4
    mail:
      queues: [mail]
      poll: 10s
      timeout: 2m
ws:
  run: soketi start --port={port}
processes:
  scheduler:
    run: php artisan schedule:work
  horizon:
    run: [php, artisan, horizon]
    watch: true
```

The first line is the yaml-language-server modeline: editors that use
yaml-language-server, such as VS Code with Red Hat's YAML extension, validate
and complete the file against the schema.

`laraveld.<env>.yaml` (with `--env <env>`) and then `laraveld.local.yaml` are
merged over it when present: mappings merge key by key, lists and scalars
replace. Keep `laraveld.local.yaml` out of version control for personal
settings. A `.yml` or `.json` file where one of these would be read is an
error asking for the rename. `laraveld config` prints the result as JSON;
`laraveld config --check` validates the files, and an error names the file,
line, column and JSON pointer, as in
`laraveld.yaml:12:7: /queue/groups/media/maxx: unknown key "maxx"; valid keys: …`.

Every key, its type, default and meaning is in the
[`laraveld.yaml` reference](docs/cli.md#laraveldyaml), generated from the
schema the files are validated against,
[`schemas/laraveld.schema.json`](schemas/laraveld.schema.json).

### Environment variables

| Variable | Default | Purpose |
|---|---|---|
| `PORT` | | The port of `serve` and `ws` when `--port` is not given. |
| `LARAVELD_PHP` | `php` | The PHP command artisan runs under, as a command string; overrides `php` in `laraveld.yaml`. |
| `LARAVELD_HTTP_ADDR` | | Serve MCP over HTTP on this address (or use `--http`). |
| `LARAVELD_HTTP` | | Truthy (`1`, `true`, `yes`) serves MCP over HTTP on the default `127.0.0.1:8765`. |
| `LARAVELD_HTTP_PATH` | `/mcp` | The MCP HTTP endpoint path (`--http-path`). |
| `LARAVELD_TOKEN` | | If set, MCP HTTP clients must send it as `Authorization: Bearer <token>` (or `X-Mcp-Token`). Ignored for stdio. |
| `LARAVELD_DOCS_URL` | `https://boost.laravel.com` | The `docs_search` backend. |
| `LARAVELD_SKIP_DOWNLOAD` | | `1` skips the binary download of the npm and Composer packages. |
| `XDG_STATE_HOME` | `~/.local/state` | Base of the per-app state directories. |
| `XDG_CACHE_HOME` | `~/.cache`, `~/Library/Caches` | Base of the npm and Composer binary cache. |
| `NO_COLOR` | | Set to turn colour off. |

Every process a command starts gets `LARAVELD=1`.

### Watch limits

Every command watches the app's files natively (inotify on Linux, kqueue on
macOS); `vendor`, `node_modules`, `storage` and the other excluded paths cost
nothing. In a very large app the OS limit can run out, and the command fails
with an error that names the limit:

```text
watch: add watch on <dir>: out of inotify watches: raise fs.inotify.max_user_watches (sudo sysctl fs.inotify.max_user_watches=524288): no space left on device
watch: add watch on <dir>: out of file descriptors: raise the open file limit (ulimit -n), and on Linux fs.inotify.max_user_instances: too many open files
watch: read events for <root>: event queue overflowed: raise fs.inotify.max_queued_events: fsnotify: queue or buffer overflow
```

- **Linux**: inotify needs one watch per directory. Raise the limit for the
  session with `sudo sysctl fs.inotify.max_user_watches=524288`, and
  permanently with `fs.inotify.max_user_watches=524288` in
  `/etc/sysctl.d/90-inotify.conf`.
- **macOS**: kqueue needs one open file per watched directory and per watched
  file. laraveld watches every directory, and watches files one by one while
  the total stays within half the soft open-file limit (the Go runtime raises
  the soft limit to the hard limit at start, 10240 on a stock Mac), which
  leaves the other half for the server and its children. Files beyond that
  budget are watched through their directory: creating, deleting, renaming or
  atomically saving them is still noticed at once, but an in-place edit is
  noticed by rescanning the directory every second. laraveld says so once:

  ```text
  watch: over the budget of 5120 descriptors (half the open-file limit of 10240); changes to the files beyond it are noticed by rescanning their directories every 1s (raise ulimit -n to watch every file instantly)
  ```

  Measured on GitHub's macOS 26 runner (limit 10240) with a synthetic app of
  8,452 watched files in 431 directories: watching every file took 8,887
  descriptors; now it takes 5,120 (the budget), in-place edits beyond the
  budget show up within about 0.85s, and the rescans cost about 5% of one
  core while idle. With a soft limit of 800 it takes 431, one per directory.
  Rerun the measurement with
  `LARAVELD_MEASURE_WATCH=1 go test ./internal/watch/ -run TestMeasureDescriptors -v`.
  To watch every file instantly, raise the limit (`ulimit -n`, or
  `launchctl limit maxfiles`) or narrow `watch.include` in `laraveld.yaml`.

### Minimum versions

The server commands assume these versions, checked against each project's
source at the tagged releases (not by running them):

| Component | Minimum | Why |
|---|---|---|
| laravel/octane on Swoole or RoadRunner | 1.0 | `octane:start --server --host --port --workers` and `octane:reload --server`; `OCTANE_PORT` is read since 1.3.6 |
| laravel/octane on FrankenPHP | 2.2 | Octane's FrankenPHP server |
| FrankenPHP (`frankenphp` server) | 1.0 | `frankenphp php-server --listen --root` |
| RoadRunner | 2023.1 (Octane 2), 2.1.1 (Octane 1) | Octane's own requirement; started by Octane, not by laraveld |
| Swoole | none enforced | started by Octane, not by laraveld |
| laravel/reverb | 1.0 | `reverb:start --host --port --debug`, `REVERB_SERVER_HOST` and `REVERB_SERVER_PORT` |
| Laravel | 8.0 | `queue:work --max-time` (database groups by default) and `artisan serve` restarting on `.env` changes |

## Development

```sh
just check        # every gate in order: vet, lint, sync-schema, sync-docs, test, build, sync-flake
just vet          # go vet ./...
just lint         # golangci-lint run (config in .golangci.yml)
just test         # go test ./...
just build        # compile-check every package
just fmt          # apply the gofumpt, gci and golines formatters
just sync-schema  # regenerate schemas/laraveld.schema.json from the devconfig types
just sync-docs    # regenerate docs/cli.md with `laraveld help --markdown`
```

`schemas/laraveld.schema.json` and `docs/cli.md` are generated; a test fails
when either is stale.

Linting runs every golangci-lint linter (`default: all`; only deprecated ones
are off, in favour of their replacements). An intentional exception is a
`//nolint:<linter> // <reason>` on the exact line, which `nolintlint` checks.

Every dev tool (Go pinned to the version go.mod declares, gopls,
golangci-lint, delve, just, git, gh) comes from the flake: `nix develop`, or
`direnv allow` (the tracked `.envrc` runs `use flake`). The shell sets
`GOTOOLCHAIN=local` and `CGO_ENABLED=0`. The package itself lives in
`nix/package.nix`; after a dependency change, `just sync-flake` refreshes its
`vendorHash`.

CI runs build, vet and test on Linux and macOS, lint and the nix check
(`ci.yml`), plus CodeQL, Grype, govulncheck and dependency review
(`security.yml`). Dependabot keeps Go modules and pinned actions current.

Releases are cut with `just release-patch|minor|major` (tags `vX.Y.Z`), which
trigger multi-arch binary builds, the nix cache push, the GitHub release, the
npm publish and the Homebrew tap bump.

## License

MIT
