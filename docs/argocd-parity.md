# Argo CD parity: the semantic contract

ksync also serves as a local replacement for Argo CD. **A manifest that syncs, waits, or fails under
Argo CD does the same under ksync on a local cluster.** The Argo CD version matches the
`argoproj/argo-cd` modules in `go.mod`.

**The rule: follow Argo CD.** Keep a difference only if a local CLI requires it, or if removing it
risks data loss or breaks documented behavior. List each difference and its reason under
[Differences](#differences). If you find an undocumented difference, remove it from the code.

ksync behaves like an Argo CD Application with automated sync, `prune: true`, and the sync options
`ServerSideApply=true`, `CreateNamespace=true`, and `ApplyOutOfSyncOnly=true`. The user-facing
summary is in `ksync help strategy` and `ksync help hooks`.

Source paths in this document are relative to the argo-cd repo. Both tools use the sync engine in
`gitops-engine/` ([ADR
20260612-gitops-engine-and-prune-safety](ADR/20260612-gitops-engine-and-prune-safety.md)).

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
- **`argocd.argoproj.io/ignore-healthcheck: "true"`** leaves a resource out of the final health
  check, not out of the check between waves. Source: `controller/health.go`.

## Apply and prune

- **A changed `roleRef` fails the sync.** `roleRef` is immutable. The live binding stays until the
  user deletes it. The sync options `ServerSideApply=false` and
  `Replace=true,Force=true` on the binding replace it, as in Argo CD.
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

These are documented behavior that people depend on. Changing one needs a decision by the
maintainer:

| ksync | Argo CD | Documented in |
|---|---|---|
| Helm renders against the cluster, so `lookup` works. A chart that ships both a CRD and a resource of that kind needs `clientRender: true`. | Renders without the cluster. | [ADR](ADR/20260614-live-cluster-helm-render.md), `ksync help strategy` |
| Creates every namespace that a resource names. | Creates only the destination namespace. A resource in another missing namespace fails. | [ADR](ADR/20260614-ensure-referenced-namespaces.md), `ksync help strategy` |
| If the API server rejects the dry run of one resource, ksync still applies the others and then fails. | Reports a ComparisonError and applies nothing. | [ADR](ADR/20260625-server-side-diff-default.md) |
| A suspended resource, such as a paused Deployment, counts as ready. | The app is Suspended. | [ADR](ADR/20260614-sync-health-gate.md) |
