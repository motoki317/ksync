# Sync your first app

[Install ksync](install.md). From a copy of the [example directory](example/) in the repository, run:

```bash
ksync render --offline-render shop
```

The output includes a ConfigMap with `greeting: hello`. This step needs no cluster, Docker, or Helm. The example has just two files: [ksync.yaml](example/ksync.yaml) selects the app and its allowed context, and [apps/shop/kustomization.yaml](example/apps/shop/kustomization.yaml) generates the ConfigMap. Keep those relative paths if you copy the files into an empty directory.

## Before connecting to a cluster

Use a disposable local cluster. Set `allowedContexts` in your copy of `ksync.yaml` to its exact kubectl context name. Do not use `*`. Check the [ownership contract](argocd-parity.md) and read the safety section of `ksync help strategy`: another app called `shop` on that cluster can share the same prune label, even in a different namespace. A sync can also take over objects with the same kind, namespace, and name.

Run the following commands one at a time. Inspect the diff before running `sync`.

```bash
ksync diff    # preview what sync will change
ksync sync    # apply, wait until Healthy, then exit
ksync watch   # sync, then sync again when files change
```

While `watch` runs, edit `greeting` in the kustomization. On a terminal, `watch` asks before applying the edit. Press Ctrl-C to stop watching. See the [manual](manual.md) to add your own apps or build images from source.
