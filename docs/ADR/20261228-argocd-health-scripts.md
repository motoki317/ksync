---
date: "2026-12-28"
author: "motoki317"
status: "accepted"
---

Supersedes [_20260624-cr-health-override](_20260624-cr-health-override.md).

# Context

gitops-engine has no health check for custom resources. Argo CD adds them as about 290 Lua scripts
in `resource_customizations/`. ksync ported one of them to Go, for an ECK `Elasticsearch`. Every
other custom resource counted as healthy as soon as it existed. As a result, waves and `needs` edges
did not wait where Argo CD waits. ksync also had its own check that marked every working
HorizontalPodAutoscaler healthy.

ksync replaces Argo CD on a local cluster ([the parity rule](../argocd-parity.md)). Both differences
broke that rule.

# Decision

`internal/engine/health.go` runs Argo CD's own scripts, unchanged, with `gopher-lua`. They come from
the package `github.com/argoproj/argo-cd/v3/resource_customizations`, which contains only embedded
files. The Go port for `Elasticsearch` and the custom HPA check are removed.

# Consequences

- ksync supports every kind that Argo CD supports. Updating the Argo CD version brings new and fixed
  checks with no code changes in ksync.
- Argo CD's own test files run as a table test against ksync, so a difference in the Lua environment
  or the script lookup fails immediately.

# Impact

- A sync now waits for custom resources that it did not wait for before, for example a cert-manager
  `Certificate` or a Gateway API `Gateway`. If the cluster cannot make one healthy, the sync times
  out and names it, in the same way Argo CD reports the app as unhealthy.
- An HPA is Degraded without a metrics server. Install one in the local cluster, or leave the HPA
  out of the local overlay.
- `argo-cd/v3` and `gitops-engine/v3` in `go.mod` must have the same version. A Renovate group moves
  them together.
- The module download grows by 58 MB. The binary grows by 3 MB (5%).

# Alternatives

- **Port each needed script to Go.** This was the earlier decision, to avoid the Lua dependency. A
  kind that nobody ported passed without a check, and nothing reported it.
- **Import `argo-cd/v3/util/lua`.** It includes the runner, but it pulls in about 1,300 packages,
  including the Argo CD server API types and clients.
- **Copy the scripts into this repo.** They would need their own update process.
