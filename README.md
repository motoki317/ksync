# ksync

ksync watches local Kubernetes manifests, rebuilds changed images, and syncs affected apps to a development cluster with ArgoCD hooks, waves, and prune. It does not hot-reload code in running pods. Run `ksync help` for the offline manual.

From `docs/example/` in a repository checkout, run `ksync render --offline-render shop` to render the sample without a cluster.

[Install](https://github.com/motoki317/ksync/blob/main/docs/install.md) · [Quickstart: sync a shop app](https://github.com/motoki317/ksync/blob/main/docs/quickstart.md) · [Command and config help](https://github.com/motoki317/ksync/blob/main/docs/manual.md) · [Contributor guide](https://github.com/motoki317/ksync/blob/main/AGENTS.md) · [MIT license](LICENSE)
