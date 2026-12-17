# Scripting and process managers

Results go to stdout; status lines, lifecycle events and errors go to stderr,
prefixed `laraveld: `. Colour is used only on a terminal and with `NO_COLOR`
unset; `--plain` turns it off, and is the default when stdout is not a terminal.
`-q` drops the status lines.

With `--json`, a result is one JSON document on stdout, a long-running command
prints one JSON object per lifecycle event on stdout (its children's output
goes to stderr; a server reloaded in place adds `reloaded` and `reload_failed`
events with the changed `paths` and the `reload_error`), and an error is
`{"error": {"code": "...", "message": "..."}}` on stderr. The exit codes and
their `--json` error codes are listed under [Exit codes](cli.md#exit-codes)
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

When laraveld dies without stopping its children (SIGKILL, a crash), they do
not outlive it: before its first child it starts a copy of itself in a session
of its own that holds a pipe to it, and when the pipe closes that copy sends
SIGTERM to every process group laraveld left running, waits 5s and kills what
is left. Failing to start it is an error; no child runs unguarded.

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
