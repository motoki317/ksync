---
date: "2026-12-28"
author: "motoki317"
status: "accepted"
---

Supersedes [_20260614-live-cluster-helm-render](_20260614-live-cluster-helm-render.md),
[_20260630-client-render-per-app](_20260630-client-render-per-app.md), and
[_20260614-ensure-referenced-namespaces](_20260614-ensure-referenced-namespaces.md).

# Context

ksync also serves as a local replacement for Argo CD ([the parity rule](../argocd-parity.md)). Four
documented behaviors broke that rule. Each let a manifest pass locally when it fails or waits under
Argo CD:

- Helm rendered with a server dry run, so `lookup` read the cluster.
- A sync created the app's namespace and every other namespace named by a resource.
- When the API server rejected the dry run of one resource, the sync still applied the others.
- A suspended resource counted as ready.

# Decision

By default, ksync behaves like an Argo CD Application with `ServerSideApply=true`. Two per-app
fields in `ksync.yaml` opt out of these defaults:

- **Render.** Helm runs `helm template` with the Kubernetes version and API versions of the cluster.
  `lookup` returns nothing, without an error. With `helmLookup: true`, Helm uses a server dry run
  and `lookup` reads the cluster. Argo CD has no such setting.
- **Namespaces.** A sync creates no namespace. With `createNamespace: true`, it creates the app's
  own `namespace` before all other resources, as `CreateNamespace=true` does. It never creates any
  other namespace. Declare another namespace with a `kind: Namespace` manifest, or list the app that
  creates it in `needs`.
- **Rejected dry run.** Before applying, ksync dry-runs each existing resource on the API server. If
  the API server rejects one, the sync applies nothing, prints every rejected resource, and compares
  again until `--timeout`, because a CRD or webhook can become ready meanwhile. `ksync diff` fails
  with the same errors. `--client-diff` skips the dry run.
- **Suspended.** A suspended resource is not ready, so the sync waits for it. A CronJob with
  `suspend: true` stays healthy. The annotation `argocd.argoproj.io/ignore-healthcheck: "true"`
  leaves a resource out of the final health check, not out of the check between waves.

# Consequences

- A missing Namespace, a chart that depends on `lookup`, and a change that the API server rejects
  show up locally before they reach Argo CD.
- A chart that ships a CRD with resources of that kind renders on a new cluster with no setting.

# Impact

- `clientRender` and `--offline-render` are removed, and ksync rejects a config that still sets
  `clientRender`. The new default matches what `clientRender` did. To render charts without a
  cluster, run `kustomize build --enable-helm --load-restrictor LoadRestrictionsNone <app path>`.
- A chart that calls `lookup` without `helmLookup: true` gets an empty result and no error, as in
  Argo CD.
- ksync does not track namespaces, so prune and `destroy` keep each one, whether `createNamespace`
  or a manifest created it.
- As in Argo CD, two changes that worked before now require `--client-diff`: an immutable field on a
  resource with `Replace=true,Force=true`, and a new field of a CRD that the same sync upgrades.
- If a webhook changes a Namespace that the manifests declare by name only, that change shows as a
  diff. The engine can hide webhook changes only on an object of which ksync owns a field, and ksync
  adds no label to a Namespace.

# Alternatives

- **A CLI flag for `lookup`.** `render`, `diff`, `sync`, and `watch` must agree, and a chart either
  needs `lookup` or does not. A run without the flag would show a false diff or fail.
- **One global `helmLookup` for all apps.** With the server dry run that `lookup` needs, Helm fails
  on a kind that the cluster does not know. A chart that ships its own CRD cannot render on a new
  cluster.
- **Remove `lookup`.** Existing local stacks use charts that resolve a Service address with it.
- **Always create the app's own namespace.** An Application without `CreateNamespace=true` fails in
  Argo CD, and ksync would hide that failure.
- **Dry-run new resources too.** More mistakes would stop a sync before it applies anything, but
  Argo CD applies the other resources of the wave in that case.
