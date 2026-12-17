# Commands

## How commands find the app

Nothing has to be configured: every command detects what the app uses from
`composer.lock`, `.env`, `config/*.php` (read statically, without booting PHP)
and the lockfiles. [`laraveld.yaml`](configuration.md#laraveldyaml) covers what detection
cannot know.

Every command acts on the Laravel app at or above the working directory (the
nearest directory with an `artisan` file), or the one `-C <dir>` names. `--env
<name>` reads `.env.<name>` instead of `.env` when it exists, as `artisan --env`
does, else the file `$APP_ENV` selects the same way, with `phpunit.xml`'s
`<env>` entries over it for `testing`.
[`cli.md`](cli.md) is the full reference of every command and flag,
generated from the code by `laraveld help --markdown`.

## serve

Runs the app's web server as its own process group and reacts to changes the
way the server needs.

| Server | Picked by `--server auto` when | Port from | Code change | `.env` or `composer.lock` change |
|---|---|---|---|---|
| `command` | `serve.run` (or only `serve.reload`) is set in `laraveld.yaml` | `$PORT` | restart | restart |
| `octane` | `laravel/octane` is in `composer.lock` (started with `serve.run` when `serve.server` is `octane`) | `config('octane.port')`, `OCTANE_PORT` | Swoole, RoadRunner: `octane:reload`; FrankenPHP: restart | restart |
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
for a server it does not own such as php-fpm. With `serve.lazy`, the server
starts on the first connection to its port and stops after `idle` (see
[lazy parts](configuration.md#lazy-parts)).

```sh
laraveld serve
laraveld serve --port 8080 --workers 4
laraveld serve -- --log-level=debug        # extra arguments go to the server
```

**Octane with your own start command.** With `serve.server: octane` (or
`--server octane`), `serve.run` replaces the `octane:start` command laraveld
builds, so `octane:start` flags such as `--caddyfile` or `--max-requests` can
live in `laraveld.yaml`. Everything else stays Octane's: the server it detects,
its reload, its reactions and its port and host keys. `{host}` and `{port}` in
`serve.run` are replaced and the port is in `$PORT`; the workers go in
`serve.run` too, so `serve.workers` is ignored and `--workers` is an error.
With `serve.server: auto`, `serve.run` is the `command` server, and with
`artisan` or `frankenphp` it is an error.

```yaml
serve:
  server: octane
  run: [php, artisan, octane:start, --server=frankenphp, "--host={host}", "--port={port}", --workers=2, --caddyfile=resources/frankenphp/Caddyfile, --max-requests=1000000]
```

**Octane on FrankenPHP runs without Octane's manager.** `octane:start` keeps a
booted PHP process (around 180 MB) running only to supervise `frankenphp run`
and reformat its logs. laraveld runs the start command (the one it builds, or
`serve.run`) with a `frankenphp` shim first on `PATH`: Octane still works out
the exact `frankenphp run` command and environment (Caddyfile, `MAX_REQUESTS`,
`CADDY_*`, Mercure, `octane.caddy.env`, the worker script and its binary
checks), the shim writes it down instead of running it, and once Octane's
process has exited laraveld runs that `frankenphp run` itself, with
`CADDY_SERVER_LOGGER=console` for readable logs. The real `frankenphp` is the
first on `PATH`, else the one in the app root, as Octane looks it up. The part's
pid in `status` is the `frankenphp` process group. When the start command exits
without starting `frankenphp run`, such as on an error while the app boots, its
output and exit code are the part's stderr and the part counts as crashed.

**Octane on FrankenPHP restarts on every change and has no reload.** An
in-process worker reload can hang behind a long streamed response, and
`octane:reload` needs the state file of the Octane process laraveld does not
keep running, so a code change restarts the whole server, and
`--on-change reload` (or `serve.on_change: reload`) is an error.

## ws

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
connect to. With `ws.lazy`, the server starts on the first connection to that
port and stops after `idle` (see [lazy parts](configuration.md#lazy-parts)).

```sh
laraveld ws
laraveld ws --port 6001 --debug
```

## run

Keeps any command running in the app's root: restarts it when the app's files
change, and after a crash with a growing delay; after repeated crashes it waits
for the next change (or, with `--no-watch`, exits 1).

```sh
laraveld run -- php artisan schedule:work
laraveld run -- php artisan horizon
laraveld run --watch app --watch config -- php artisan app:consume-events
```

## up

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
keep running. One file watcher serves every part. A lazy part (see
[lazy parts](configuration.md#lazy-parts)) is `idle` until the first
connection to its port starts it, under `up` as under its own command, and is
stopped again after `idle` without a connection.

```sh
laraveld up
laraveld up --except vite
laraveld up --only serve,queue
laraveld up --open
```

`--open` opens a part's URL in the default browser (`xdg-open` on Linux,
`open` on macOS) once its port accepts connections, or at once when it is lazy
and `idle`, since the browser's request starts it. The part is the one
`--open-part <name>` names, else `open` in `laraveld.yaml`, else `vite` when it
has a `port`, any other process with a `port`, or `serve`. A process with a
`port` has the URL `http://127.0.0.1:<port>`; a host of `0.0.0.0` or `::` opens
as `127.0.0.1`. `--open-part` and `open` open without `--open`; `--no-open`
does not. A part not up within 2m, or a browser that cannot be started, is a
status line; the stack runs on either way.

Each part runs in one command per app: either `up` or the part's own command. A
second command for a running part exits 1.

## status, logs, restart, stop

These talk to whatever `up`, `serve`, `queue`, `ws` or `run` runs for the app,
from any shell. Each command keeps its state file, its parts' logs and a lock
per part in `$XDG_STATE_HOME/laraveld/<app>-<hash>/` (default
`~/.local/state`), and its control socket in
`/tmp/laraveld-<uid>/<hash>/`, which stays within the unix socket path limit
however deep the state directory is. `/tmp/laraveld-<uid>` is created with mode
0700, and every command refuses it unless it is a real directory (not a
symlink) owned by you with mode 0700.

- `status` shows every part: its state (`starting`, `running`, `backoff`,
  `gave_up`, `stopped`, or `idle` for a lazy part waiting for a connection),
  pid or workers, port, restarts, reloads and the reason of the last restart or
  reload. It exits 0 when every part runs or is idle, 1 when one does not and 4
  when nothing runs. `--wait` first waits until every part runs or is idle and
  every running listening part accepts connections, and exits 5 after
  `--timeout` (1m); an idle part's port is held by laraveld and not dialled,
  which would start it. A queue group's failed probe shows as `probe failed:
  <why>` in the last column and as `probe_error` with `--json`, next to the
  last backlog read (`pending`, `reserved`, `delayed`).
- `status --busy` is a quiet predicate for a process manager that stops
  `queue` when idle (see [Queue](queue.md#running-under-a-process-manager)):
  it exits 0 when any queue group has work and 1 when none has, also when
  no queue group or nothing at all runs. A group has work while it has
  workers, or while its last backlog has pending, reserved or delayed jobs;
  delayed ones count because nothing wakes a stopped `queue` when they fall
  due. A group laraveld cannot tell about has work while it runs, so no job is
  cut off: one with no backlog read yet, one whose last probe failed (the
  reason goes to stderr) and a fixed group, which always has its workers. A
  stopped group has none. `--json` prints `{"busy": …, "parts": [{"name",
  "busy", "reason"}]}`; `--busy` with `--wait` is a usage error.
- `logs [name]` shows the newest output of one part, every part of a prefix
  such as `queue` (all queue groups) with each line prefixed by its part,
  or of every part; each part keeps its newest 2 MiB. A part's log outlives the
  command that ran it, clean exit or not, until the part runs again; `logs`
  exits 4 only when nothing ever ran. `-f` follows, also across restarts and
  a later run of a stopped part, and `-n` sets the number of lines.
- `restart [name...]` restarts parts (every part without names) and waits until
  they run again: a process is stopped and started, a queue group drains its
  workers, a server `serve` does not run itself is reloaded, and an idle lazy
  part stays idle.
- `stop` asks every command running parts of the app to shut down as SIGTERM
  would, and waits until each has exited.

```sh
laraveld status
laraveld status --busy || echo idle
laraveld logs queue:default -n 20
laraveld restart serve
laraveld -C ../shop stop
```

## config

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
[modeline](configuration.md#laraveldyaml).

```sh
laraveld config
laraveld config --env testing
laraveld config --check
```

## Minimum versions

The server commands assume these versions, checked against each project's
source at the tagged releases (not by running them):

| Component | Minimum | Why |
|---|---|---|
| laravel/octane on Swoole or RoadRunner | 1.0 | `octane:start --server --host --port --workers` and `octane:reload --server`; `OCTANE_PORT` is read since 1.3.6 |
| laravel/octane on FrankenPHP | 2.2 | Octane's FrankenPHP server, which looks `frankenphp` up on `PATH` first and starts it as `frankenphp run` |
| FrankenPHP (`frankenphp` server) | 1.0 | `frankenphp php-server --listen --root` |
| RoadRunner | 2023.1 (Octane 2), 2.1.1 (Octane 1) | Octane's own requirement; started by Octane, not by laraveld |
| Swoole | none enforced | started by Octane, not by laraveld |
| laravel/reverb | 1.0 | `reverb:start --host --port --debug`, `REVERB_SERVER_HOST` and `REVERB_SERVER_PORT` |
| Laravel | 8.0 | `queue:work --max-time` (database groups by default) and `artisan serve` restarting on `.env` changes |
