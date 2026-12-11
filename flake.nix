{
  description = "ksync — local-development sync loop for Kubernetes (watch local kustomize dirs; render/diff/apply with ArgoCD-parity semantics)";

  nixConfig = {
    extra-substituters = [ "https://motoki317-ksync.cachix.org" ];
    extra-trusted-public-keys = [ "motoki317-ksync.cachix.org-1:uDM0RWapTkolNEgkcqQIGpmJc3bumFf+y3RYj50jQA0=" ];
  };

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
    git-hooks = {
      url = "github:cachix/git-hooks.nix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs = { self, nixpkgs, flake-utils, git-hooks }:
    flake-utils.lib.eachDefaultSystem (system:
      let
        pkgs = import nixpkgs { inherit system; };

        # Match the Go version in go.mod.
        buildGoModule = pkgs.buildGoModule.override { go = pkgs.go_1_26; };

        version = self.shortRev or self.dirtyShortRev or "dev";

        # Git-hook entrypoints. They delegate to the justfile recipes (the single
        # source of truth for the project's commands) and only supply the toolchain
        # on PATH. GOTOOLCHAIN=local pins go to the nix-provided go_1_26 (which
        # satisfies go.mod) so no toolchain is fetched at hook time.
        preCommitHook = pkgs.writeShellApplication {
          name = "ksync-pre-commit";
          runtimeInputs = [ pkgs.go_1_26 pkgs.just ];
          text = ''
            export GOTOOLCHAIN=local
            just pre-commit
          '';
        };
        # The flake build needs the host’s nix on PATH.
        nixBuildHook = pkgs.writeShellApplication {
          name = "ksync-nix-build";
          runtimeInputs = [ pkgs.just ];
          text = "just nix-build";
        };

        # Keep hooks out of flake checks: the sandbox lacks the working tree’s Go cache and nested Nix.
        preCommitCheck = git-hooks.lib.${system}.run {
          src = ./.;
          hooks = {
            ksync-pre-commit = {
              enable = true;
              name = "ksync build + checks (just build, gofmt, vet, go test incl. leakcheck)";
              entry = pkgs.lib.getExe preCommitHook;
              language = "system";
              pass_filenames = false;
            };
            # Limit the slow Nix build hook to dependency and flake changes to catch stale vendor hashes.
            ksync-nix-build = {
              enable = true;
              name = "nix build .#ksync (only on go.mod/go.sum/flake changes)";
              entry = pkgs.lib.getExe nixBuildHook;
              language = "system";
              pass_filenames = false;
              files = "(^go\\.(mod|sum)$|^flake\\.(nix|lock)$)";
            };
          };
        };
      in
      {
        packages = {
          default = self.packages.${system}.ksync;

          ksync = buildGoModule {
            pname = "ksync";
            inherit version;
            src = ./.;
            # proxyVendor hashes downloaded modules rather than packages imported by source files,
            # so a source-only import change does not stale vendorHash.
            proxyVendor = true;
            vendorHash = "sha256-6p+zigs5pWDtVlhbM80DXVMtiUZpTpL9yRo0/pOhAaw=";
            subPackages = [ "cmd/ksync" ];
            ldflags = [ "-s" "-w" "-X main.version=${version}" ];
            env.CGO_ENABLED = 0;

            meta = {
              description = "Local-development sync loop for Kubernetes";
              homepage = "https://github.com/motoki317/ksync";
              license = pkgs.lib.licenses.mit;
              mainProgram = "ksync";
            };
          };
        };

        apps.default = {
          type = "app";
          program = "${self.packages.${system}.ksync}/bin/ksync";
        };

        devShells.default = pkgs.mkShell {
          inherit (preCommitCheck) shellHook;
          packages = (with pkgs; [
            go_1_26
            gopls
            golangci-lint
            just
            kubectl
            (kustomize.overrideAttrs (old: {
              # Newer renderer libraries require newer Kubernetes modules or Go 1.27.
              version = "5.8.1";
              src = old.src.override { hash = "sha256-IFof+h6GBlI19ygufNvQ6HgwGbmS0xR5CmrFafknHf0="; };
              vendorHash = "sha256-0nlI8QmZCzSZXlQKs5ZkAwrRMKaQUoFpDuj60gURlf8=";
            }))
            kubernetes-helm
          ]) ++ preCommitCheck.enabledPackages;
        };
      });
}
