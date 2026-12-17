# laraveld.yaml and environment

## laraveld.yaml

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
open: serve
```

The first line is the yaml-language-server modeline: editors that use
yaml-language-server, such as VS Code with Red Hat's YAML extension, validate
and complete the file against the schema.

A queue group can take its queues from a JSON file of the app instead, such as
`queues_from: package.json#/queues/big`; see
[queue](queue.md#queue).

`open` names the part whose URL `laraveld up` opens in the browser once it is
up, as `up --open-part` does; `up --no-open` skips it, and a part that does not
run in this `up` is skipped with a status line. See [up](commands.md#up).

`laraveld.<env>.yaml` (with `--env <env>`) and then `laraveld.local.yaml` are
merged over it when present: mappings merge key by key, lists and scalars
replace. Keep `laraveld.local.yaml` out of version control for personal
settings. A `.yml` or `.json` file where one of these would be read is an
error asking for the rename. `laraveld config` prints the result as JSON;
`laraveld config --check` validates the files, and an error names the file,
line, column and JSON pointer, as in
`laraveld.yaml:12:7: /queue/groups/media/maxx: unknown key "maxx"; valid keys: …`.

Every key, its type, default and meaning is in the
[`laraveld.yaml` reference](cli.md#laraveldyaml), generated from the
schema the files are validated against,
[`schemas/laraveld.schema.json`](../schemas/laraveld.schema.json).

## Lazy parts

`serve.lazy`, `ws.lazy` and `processes.<name>.lazy` make a part start on the
first connection to its port instead of at once. laraveld holds the part's
public port itself; the first connection starts the server on a free loopback
port picked once per run (a restarted server comes back on the same one) and
every connection is proxied to it at the TCP level, so TLS, websockets and
HTTP/2 pass through untouched. A connection waits up to 2m for the server to
accept. Once no connection has been open for `idle` (default `10m`), the server
is stopped and the part is `idle` again; the next connection starts it. While
a part is idle, file changes are ignored and `restart` answers at once. Lazy
is off by default.

```yaml
idle: 10m
serve:
  server: octane      # or auto: Octane, FrankenPHP, artisan and serve.run all work
  lazy: true
ws:
  lazy: true          # Reverb, or ws.run with {port}
processes:
  webpack:
    run: npx webpack serve
    port: 3000
    port_env: WEBPACK_DEV_SERVER_PORT
    lazy: true
    env:
      WEBPACK_DEV_SERVER_PORT: "{port}"
```

serve and ws keep the port they resolve without laziness. A process needs
`port` (1-65535) or `port_env` to be lazy. `port_env` names a key of the
app's `.env` (or environment) holding the port, so each checkout of an app
can listen on its own; `port` is its default when the key is unset. `url`
is what `status` shows and `up --open` opens, `{host}` and `{port}` being the
public ones (such as `https://app.test:{port}/` for a dev server behind TLS);
without it the URL is `http://127.0.0.1:<port>`; `{host}` and `{port}` in its `run` and `env`
values are replaced, and it gets the port in `$PORT`, which is the loopback
port when lazy. Without `port`, a process may not use `{host}` or `{port}`.
`serve.lazy` needs a server process, so it is an error with only
`serve.reload`. Connections made straight to the loopback port, such as an
HMR socket a dev server points at its own port, reach the server but do not
keep it running.

## Environment variables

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
