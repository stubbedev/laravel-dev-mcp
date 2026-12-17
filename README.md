# laraveld

A dev CLI for Laravel. One command runs your web server, autoscaled queue
workers, websocket server and Vite, and restarts whatever a file change affects.
The same binary is an [MCP](https://modelcontextprotocol.io) server for coding
agents.

Most apps need no config. Full reference: [`docs/cli.md`](docs/cli.md) or
`laraveld <command> --help`.

## Install

```sh
npm install -g @stubbedev/laraveld          # or: npx -y @stubbedev/laraveld@latest up
composer require --dev stubbedev/laraveld   # then: vendor/bin/laraveld up
brew install stubbedev/tap/laraveld
nix profile install github:stubbedev/laraveld
go install github.com/stubbedev/laraveld@latest
```

Binaries for linux (amd64, arm64) and macOS (arm64) are on the
[releases page](https://github.com/stubbedev/laraveld/releases).

## Usage

```sh
laraveld up                          # serve + queue + ws + vite + your processes
laraveld up --except vite
laraveld up --only serve,queue

laraveld status                      # parts, ports, restarts
laraveld logs serve -f
laraveld restart queue:default
laraveld stop
```

Each part on its own:

```sh
laraveld serve                       # Octane, FrankenPHP or artisan serve, detected
laraveld serve --port 8080 --workers 4

laraveld queue                       # workers scale with the backlog, 0 when idle
laraveld queue --queues high,default --max 3
laraveld queue --queues transcode --timeout 1h --memory 512

laraveld ws                          # Reverb, or ws.run from laraveld.yaml
laraveld run -- php artisan schedule:work
```

Scripting:

```sh
laraveld up & laraveld status --wait && npx playwright test
laraveld status --json | jq -r '.commands[].parts[] | select(.name == "serve") | .url'
laraveld config --check              # validate laraveld.yaml in CI
```

Queue backlogs are read for `redis`, `database`, `beanstalkd` and `sqs`. Other
drivers run fixed workers. Horizon supervisors become queue groups. On Redis,
idle workers wake instantly through keyspace notifications. laraveld turns them
on with `CONFIG SET` and restores the old value when it exits; `--no-wake` turns
this off.

## Config

Optional, in `laraveld.yaml` at the app root:

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/stubbedev/laraveld/master/schemas/laraveld.schema.json
serve:
  server: octane
  workers: 4
queue:
  connection: redis
  groups:
    default: { queues: [high, default], max: 4 }
    mail:    { queues: [mail], timeout: 2m }
processes:
  scheduler:
    run: php artisan schedule:work
```

`laraveld.<env>.yaml` (selected with `--env`) and `laraveld.local.yaml` are
merged over it. Run `laraveld config` to see the merged result. Every key is
documented in the [reference](docs/cli.md#laraveldyaml).

## MCP

The MCP server replaces [laravel/boost](https://github.com/laravel/boost) and
[laravel-telescope-mcp](https://github.com/lucianotonet/laravel-telescope-mcp),
with nothing to install in the app:

```json
{
  "mcpServers": {
    "laraveld": { "command": "laraveld", "args": ["mcp"] }
  }
}
```

Without a global install, use `"command": "npx", "args": ["-y", "@stubbedev/laraveld@latest", "mcp"]`.
The Composer package writes this entry into `.mcp.json` for you. To serve
several repos over one HTTP endpoint:

```sh
laraveld mcp --http                  # 127.0.0.1:8765/mcp, pick the repo with the X-Mcp-Root header
```

Tools: `app_info`, `doctor`, `routes`, `config`, `models`, `logs`, `artisan`,
`tinker`, `absolute_url`, `docs_search`, `db_connections`, `db_schema`,
`db_query` (read-only), `state` (cache and queue), `profile` (N+1 detection),
`dev_status`, `dev_restart`, `telescope` and `telescope_prune`.

## More

- [Install channels and download caching](docs/install.md)
- [Command behaviour](docs/commands.md): `serve`, `ws`, `run`, `up`, `status`, `config`, minimum versions
- [Queue drivers and Redis](docs/queue.md): beanstalkd, SQS, Horizon, failover, clustering, keyspace wake, fixed workers
- [MCP server](docs/mcp.md): transports, every tool, PHP parsing limits
- [laraveld.yaml and environment variables](docs/configuration.md)
- [Watching](docs/watch.md): inotify on Linux, FSEvents on macOS, and their limits
- [Scripting, JSON events and process managers](docs/scripting.md): Procfile, systemd, on-demand start
- [Development](docs/development.md): `just check`, Nix flake, CI, releases
- [CLI reference](docs/cli.md): every command and flag, exit codes, schema

## Development

```sh
nix develop      # or direnv allow
just check       # vet, lint, generated files, test, build
just release-patch
```

## License

MIT
