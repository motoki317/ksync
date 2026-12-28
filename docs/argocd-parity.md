# Argo CD parity: the semantic contract

ksync also serves as a local replacement for Argo CD. **A manifest that syncs, waits, or fails under
Argo CD does the same under ksync on a local cluster.** The Argo CD version matches the
`argoproj/argo-cd` modules in `go.mod`.

**The rule: follow Argo CD.** Keep a difference only if a local CLI requires it, or if removing it
risks data loss or breaks documented behavior. List each difference and its reason under
[Differences](#differences). If you find an undocumented difference, remove it from the code.

ksync behaves like an Argo CD Application with automated sync, `prune: true`, and the sync options
`ServerSideApply=true` and `ApplyOutOfSyncOnly=true`. An app with `createNamespace: true` also has
`CreateNamespace=true`. The user-facing summary is in `ksync help strategy` and `ksync help hooks`.

Source paths in this document are relative to the argo-cd repo. Both tools use the sync engine in
`gitops-engine/` ([ADR
20260612-gitops-engine-and-prune-safety](ADR/20260612-gitops-engine-and-prune-safety.md)).

## Render

- **Charts render as Argo CD renders them:** `helm template` with the Kubernetes version and the API
  versions of the cluster. The Helm function `lookup` returns nothing, without an error. Source:
  `util/kustomize/kustomize.go`.

## Hooks and waves

- **Hook detection does not depend on the source.** The engine reads annotations on rendered objects
  from Helm, kustomize, or plain YAML. `IsHook()` checks `argocd.argoproj.io/hook`. When that
  annotation is absent, it falls back to `helm.sh/hook`, except for the value `crd-install`. Source:
  `gitops-engine/pkg/sync/hook/`.
- **Hook type mapping** (`gitops-engine/pkg/sync/hook/helm/type.go`):
  - `pre-install`, `pre-upgrade` → **PreSync**
  - `post-install`, `post-upgrade` → **PostSync**. It runs after the main apply succeeds and the
    resources are Healthy.
  - `crd-install` → a normal resource
  - any other value (`test`, `pre-rollback`, `post-rollback`) → ignored. The object counts as a hook
    with no sync phase. The engine never applies it.
- **When `argocd.argoproj.io/sync-wave` is absent, `helm.sh/hook-weight` is the sync wave**, even on
  an object with an Argo CD hook annotation. Source: `gitops-engine/pkg/sync/syncwaves/waves.go`.
- **`helm.sh/hook-delete-policy` maps one-to-one** (`before-hook-creation`, `hook-succeeded`,
  `hook-failed`). The engine adds these to any `argocd.argoproj.io/hook-delete-policy` values on the
  same object. When no policy is set, the default is `BeforeHookCreation`, as in Helm.
- **Key difference from Helm:** `post-install` hooks run again on every sync that changes a
  resource, not only on the first install.
- **Between waves, ksync waits two seconds before it reads health.** This delay gives operators time
  to react to the new spec. Source: `delayBetweenSyncWaves` in `controller/sync.go`.

## Health

- **Health checks are Argo CD's own.** ksync runs the checks in `gitops-engine/pkg/health` and the
  Lua scripts in `resource_customizations/` unchanged ([ADR
  20261228-argocd-health-scripts](ADR/20261228-argocd-health-scripts.md)). For example, a
  HorizontalPodAutoscaler is Degraded on a cluster without a metrics server.
- **A suspended resource is not ready**, for example a paused Deployment. A CronJob with
  `suspend: true` is Healthy.
- **`argocd.argoproj.io/ignore-healthcheck: "true"`** leaves a resource out of the final health
  check, not out of the check between waves. Source: `controller/health.go`.

## Apply and prune

- **If the API server rejects a change to an existing resource, the sync applies nothing.** Before a
  sync, a server-side apply in dry-run mode compares each resource that exists. An error is a
  `ComparisonError` in Argo CD. `--client-diff` skips this dry run, as `ServerSideDiff=false` does.
  Source: `controller/state.go`. Three cases:
  - An immutable field, such as `roleRef`, cannot change, not even with `Replace=true,Force=true` on the
    resource. With `--client-diff`, that option replaces the resource.
  - An app cannot upgrade a CRD and use its new field in the same sync.
  - A new resource gets no dry run. If the API server rejects one, the sync still
    applies the others in the same wave.
- **`createNamespace: true` creates only the app's own namespace, before all other resources.** If the
  manifests hold that Namespace, the manifest is applied instead. Without the field, a missing
  namespace fails the sync. Source: `controller/sync_namespace.go`.
- **CustomResourceDefinitions are applied but never tracked**, so neither prune nor `destroy`
  deletes one. Deleting a CRD deletes every custom resource of its kind. Source:
  `reposerver/repository/repository.go`.
- **`argocd.argoproj.io/ignore-differences`** leaves the fields that it names out of the diff. A
  change to another field still applies the whole manifest. Source: `util/argo/diff/ignore.go`.
- **`destroy` keeps a resource** with `argocd.argoproj.io/sync-options: Delete=false` or
  `helm.sh/resource-policy: keep`. Source: `shouldBeDeleted` in `controller/appcontroller.go`.
- **An empty render does not prune the whole app**, as with `allowEmpty: false`.

## Differences

A local CLI forces these:

| ksync | Argo CD | Reason |
|---|---|---|
| A sync fails if the app is not healthy within `--timeout`. | The sync ends after the last wave, and the app stays Progressing or Degraded. | A command needs an exit code, and `needs` must know when a dependency is ready ([ADR](ADR/20260614-sync-health-gate.md)). |
| A failed sync retries until `--timeout` and keeps the hooks that succeeded. | Each retry runs all hooks again, up to the retry limit. | No controller runs later, so the command retries by itself ([ADR](ADR/20260709-sync-convergence-retry.md)). |
| After an incomplete sync, the next sync skips unrun hooks if nothing changed. A Degraded hook runs again. | The operation stays open and continues. | No state survives the process. `--force` runs every hook ([ADR](ADR/20260616-hook-rerun-on-failure.md)). |
| `ksync sync` applies only changed resources, and no wave waits for an unchanged one. In a sync with several steps, a later step can apply an unchanged resource again. | The same with `ApplyOutOfSyncOnly=true`, which is not the default. | The edit loop has a two-second target ([ADR](ADR/20260612-sync-performance.md)). |
| Nothing reverts a manual change until the next sync. | `selfHeal` reverts it. | `sync` exits, and `watch` reacts to files. |
| ksync has no settings from `argocd-cm`, an Application, or an AppProject: `resource.exclusions`, custom health scripts, app-level `ignoreDifferences`. | Configured per installation. | No Argo CD installation exists to supply these settings. |
| No `managedNamespaceMetadata`. | It sets labels and annotations on the created namespace. | A `kind: Namespace` manifest does the same. |
| `PreDelete` and `PostDelete` hooks never run. | They run when the app is deleted. | `destroy` works without a render, because the manifests can be gone. |
| `destroy --yes` also confirms `Delete=confirm`. | The user confirms on the Application. | No Application object exists. |
| `compare-options: IgnoreExtraneous` has no effect. | An extra resource alone does not start an automated sync. | Each run of `ksync sync` is a sync. |
| `Prune=confirm` never gets a confirmation, so the sync times out. | The user confirms on the Application. | No Application object exists. |

These protect data:

| ksync | Argo CD | Reason |
|---|---|---|
| Tracks with its own label, `ksync.dev/app: <app>`, in the whole cluster. | `argocd.argoproj.io/tracking-id` or `app.kubernetes.io/instance`. | Prevents either tool from pruning resources owned by the other. |
| Never prunes or deletes a Namespace. | Prunes a tracked one with all its contents. | Other apps can use the namespace. |
| `destroy` keeps a resource with `Prune=false`. | Deleting the app deletes it. | The annotation marks the resource to keep. |

This one is a choice, and it is off by default:

| ksync | Argo CD | Reason |
|---|---|---|
| With `helmLookup: true`, Helm `lookup` reads the cluster. | `lookup` always returns nothing. | Local stacks use charts that need it, for example to find a Service address ([ADR](ADR/20261228-argocd-sync-defaults.md)). |
