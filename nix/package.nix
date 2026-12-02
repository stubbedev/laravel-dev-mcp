{
  perSystem = {
    inputs',
    lib,
    pkgs,
    self',
    ...
  }: {
    packages = {
      default = self'.packages.laravel-dev-mcp;
      laravel-dev-mcp = (pkgs.buildGoModule.override {go = inputs'.devtools.packages.go;}) rec {
        pname = "laravel-dev-mcp";
        # Release-managed: `just sync-flake <version>` rewrites this on a tag bump.
        version = "0.0.17";

        src = lib.fileset.toSource {
          root = ../.;
          fileset = lib.fileset.difference (lib.fileset.gitTracked ../.) (
            lib.fileset.unions [
              ../flake.nix
              ../flake.lock
              ../nix
            ]
          );
        };

        # buildGoModule fetches Go deps through the module proxy and hashes the
        # resulting vendor tree; `vendorHash` pins that hash so the sandboxed build
        # is reproducible. Bump after any `go get` / `go mod tidy` that changes
        # go.sum: `nix build` prints the expected hash on mismatch, or run
        # `just sync-flake`.
        # go-sum: 62b9c5cf82e454234b83dbc373f520123790edbad658baec1a1dddba87013058
        vendorHash = "sha256-qwK1DtN1V0p8Yf+1kx3ooRwDkuEHXKyQu7I1PcxVUHQ=";

        subPackages = ["."];

        env.CGO_ENABLED = 0;

        ldflags = [
          "-s"
          "-w"
          "-X github.com/stubbedev/laravel-dev-mcp/version.Version=${version}"
        ];

        doCheck = true;

        meta = {
          description = "MCP server for local Laravel development (DB, logs, routes, config, models, Telescope)";
          homepage = "https://github.com/stubbedev/laravel-dev-mcp";
          license = lib.licenses.mit;
          mainProgram = "laravel-dev-mcp";
          platforms = lib.platforms.unix;
        };
      };
    };

    apps = {
      default = self'.apps.laravel-dev-mcp;
      laravel-dev-mcp = {
        type = "app";
        program = lib.getExe self'.packages.laravel-dev-mcp;
      };
    };

    checks.build = self'.packages.laravel-dev-mcp;
  };
}
