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
[`laraveld.yaml` reference](cli.md#laraveldyaml), generated from the
schema the files are validated against,
[`schemas/laraveld.schema.json`](../schemas/laraveld.schema.json).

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
