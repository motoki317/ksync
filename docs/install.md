# Install ksync

- **Nix** (flakes): run `nix run github:motoki317/ksync -- <command>`, or add ksync to a
  project's devShell:

  ```nix
  # flake.nix
  inputs.ksync.url = "github:motoki317/ksync";
  # then add to your devShell's packages:
  #   inputs.ksync.packages.${system}.default
  ```

  Prebuilt binaries are in the `motoki317-ksync` Cachix cache. `nix run` asks you to accept it,
  and Nix uses it only if you are a trusted user. Nix never applies the cache setting of an
  input flake, so for a devShell add the cache to your own Nix config (for example,
  `/etc/nix/nix.conf`):

  ```ini
  extra-substituters = https://motoki317-ksync.cachix.org
  extra-trusted-public-keys = motoki317-ksync.cachix.org-1:uDM0RWapTkolNEgkcqQIGpmJc3bumFf+y3RYj50jQA0=
  ```

  Without the cache, Nix builds ksync from source. Do not set
  `inputs.ksync.inputs.nixpkgs.follows`: it changes ksync's build inputs, so the cached binary no
  longer matches.

- **Binary**: download the archive for your platform (Linux or macOS, amd64 or arm64) from the
  [releases page](https://github.com/motoki317/ksync/releases). Put `ksync` on your `PATH`.

kustomize is built in. Two tools are optional: `helm` 3.17 or later on your `PATH` for
kustomizations that use `helmCharts`, and `docker` for apps that build images from source.

Next: [render your first app](quickstart.md).
