# Development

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

CI (`ci.yml`) builds, vets and tests on Linux, cross-compiles, vets and
lints for darwin/arm64 on Linux, and runs lint and the nix check. `security.yml`
runs CodeQL, Grype, govulncheck and dependency review. Dependabot keeps Go
modules and pinned actions current.

Releases are cut with `just release-patch|minor|major` (tags `vX.Y.Z`), which
trigger the binary builds (darwin cross-compiled on Linux), the nix cache
push, the GitHub release, the npm publish (trusted publishing, no token) and
the Homebrew tap bump.
