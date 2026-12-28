# Operator manual

## Task guides

- [Install the binary](install.md), then [render your first app without a cluster](quickstart.md).
- [Select apps and a context](../cmd/ksync/topics/config.md#select-apps-and-a-context), [activate a profile](../cmd/ksync/topics/config.md#select-a-profile-or-a-single-app), or [patch a machine-specific path](../cmd/ksync/topics/config.md#patch-a-machine-specific-path).
- [Build from source](../cmd/ksync/topics/builds.md#build-an-image-from-source), [load images into the cluster](../cmd/ksync/topics/builds.md#load-images-into-a-cluster), or [share an image between apps](../cmd/ksync/topics/builds.md#share-an-image-between-apps).
- [Build a group of images](../cmd/ksync/topics/builds.md#build-several-images-with-one-command) or [deploy a prebuilt tag](../cmd/ksync/topics/builds.md#deploy-a-prebuilt-tag).
- Diagnose a timeout, failed image pull, or missed edit: `ksync help troubleshooting`.

## Reference

| Look up | Where to find the entry |
|---|---|
| Command flags and defaults | `ksync -h` for root flags; `ksync watch -h`, `ksync sync -h`, `ksync diff -h`, `ksync render -h`, `ksync images -h`, or `ksync destroy -h` for the flags accepted by that command |
| `ksync.yaml` keys | [Apps, contexts and patches](../cmd/ksync/topics/config.md#configuration-reference) · [Builds, groups and loaders](../cmd/ksync/topics/builds.md#build-reference) |
| Variables | [Config and patch variables](../cmd/ksync/topics/config.md#environment-reference) · [Overrides and command environment](../cmd/ksync/topics/builds.md#environment-reference) · `NO_COLOR`: see Output in `ksync help strategy` |
| Sync phases, retries, adoption and prune | `ksync help strategy` · [ArgoCD contract](argocd-parity.md) |
| Hooks and wave ordering | `ksync help hooks` |

Without this checkout, use `ksync help config` and `ksync help builds` for the same guides and reference entries. Kustomize exec plugins (such as ksops) are not supported; a kustomization that uses one fails to render.
