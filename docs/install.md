# Install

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
[MCP](mcp.md)); Composer prompts once to trust the plugin, or pre-approve it with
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

laraveld.yaml, server and queue behaviour: see [the README](../README.md) and the other pages in this directory.
