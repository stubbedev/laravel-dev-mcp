{
  perSystem = {
    inputs',
    lib,
    pkgs,
    self',
    ...
  }: {
    packages = {
      default = self'.packages.laraveld;
      laraveld = (pkgs.buildGoModule.override {go = inputs'.devtools.packages.go;}) rec {
        pname = "laraveld";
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
        # go-sum: 144f7f609d4eb70090cd28364c25d6d2551ecfd509659cb85a3d8c3d35d60813
        vendorHash = "sha256-VcaGJZ1P++E/92aw+CwRLBjYGElj18tXltAqQAIkRDE=";

        subPackages = ["."];

        env.CGO_ENABLED = 0;

        ldflags = [
          "-s"
          "-w"
          "-X github.com/stubbedev/laraveld/version.Version=${version}"
        ];

        doCheck = true;

        nativeBuildInputs = [pkgs.installShellFiles];

        postInstall = lib.optionalString (pkgs.stdenv.buildPlatform.canExecute pkgs.stdenv.hostPlatform) ''
          installShellCompletion --cmd ${pname} \
            --bash <($out/bin/${pname} completion bash) \
            --fish <($out/bin/${pname} completion fish) \
            --zsh <($out/bin/${pname} completion zsh)
        '';

        meta = {
          description = "Laravel dev CLI (serve with reload, autoscaled queues, websockets) and MCP server";
          homepage = "https://github.com/stubbedev/laraveld";
          license = lib.licenses.mit;
          mainProgram = "laraveld";
          platforms = lib.platforms.unix;
        };
      };
    };

    apps = {
      default = self'.apps.laraveld;
      laraveld = {
        type = "app";
        program = lib.getExe self'.packages.laraveld;
      };
    };

    checks.build = self'.packages.laraveld;
  };
}
