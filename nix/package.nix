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
        version = "0.0.18";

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
        # go-sum: a4b70fd938f48cee539ce3b875c611741e3522d32c8facd6c5905ff6dc6aafe1
        vendorHash = "sha256-3NBoG3k4Ozrb8HImVmwsPEznMVXdldRvqhDc+E4bjbY=";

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
