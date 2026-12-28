# Agent guide

Users read [README.md](README.md) and the CLI help (`ksync help`).

## What ksync is

ksync is a local-development sync loop for Kubernetes. `ksync watch` is a long-running process
that watches local `kustomization.yaml` directories. On a change, it renders, diffs, and applies
the affected app to a local cluster, with Argo CD sync semantics. `ksync sync` does one pass and
exits. An app's `build` entries extend the loop to source code: docker build, dev tag, image
injection, sync.

The target for a single-app edit is p50 ≤ 2s and p95 ≤ 5s from change to applied, not counting
hook Job runtime. No automated test checks it. `watch` prints how long each stage took.

If design or docs choices conflict, choose what is easy for users and straightforward, with no
bloated docs. Bloat is redundancy, not depth that a user needs. Fix the redundancy instead of
deleting reference content. `ksync <cmd> -h` must stay self-sufficient. If a docs change forces a
choice between lean and comprehensive, ask the user.

## Non-negotiable constraints

Reopen these constraints only with new evidence.

- **Long-running process with a warm cluster cache.** gitops-engine's `pkg/cache` keeps cluster
  watches open between syncs. This is the speed advantage over one-shot CLIs. Never spawn a
  process per change.
- **Follow Argo CD.** Before you change what makes a sync apply, wait, or fail, read the rule in
  [docs/argocd-parity.md](docs/argocd-parity.md). A new difference needs a reason there.
- **Engine:** `github.com/argoproj/argo-cd/gitops-engine/v3`, the maintained copy inside the argo-cd
  repo. Its version in `go.mod` is the Argo CD release that ksync matches. `argo-cd/v3`, which holds
  the health scripts, must have the same version. The `k8s.io/*` modules
  follow the engine's pin. Keep engine calls behind `internal/engine`. CI has no cluster, so test
  `sync`, `diff`, and a prune on a throwaway cluster before you merge a bump.
- **Rendering:** kustomize with `helmCharts` inflation (`--enable-helm`, which needs the helm
  binary). One kustomization can hold many chart releases that share a local `chartHome`. Keep
  kustomize and helm versions close to the ones that ArgoCD bundles. `go.mod` pins the in-process
  kustomize (`sigs.k8s.io/kustomize/api`). The flake pins the helm and kustomize binaries.
- **Apply:** server-side apply. ksync stamps a tracking label on every resource it applies and
  prunes each app by that label. Prune must never touch a resource that ksync does not own.
- **Context safety:** ksync runs only against a kubectl context listed in `allowedContexts`. It
  never reads the kubeconfig's current-context.

## Where to make a change

- `cmd/ksync`: Cobra tree and flags in `cli.go`, operator manual in `help.go`. Keep the five help topics and test their references and example flags. Cluster operations (`sync`, `watch`, `destroy`, and `images --live`) use `signalContext`: cancel on the first Ctrl-C, exit on the second.
- `internal/config`: validate `ksync.yaml`, app/profile selection and the context allowlist.
- `internal/build`: fingerprint-based dev tags, build groups and image loading. Serialize loads; serialize a group's commands unless it sets `parallel: true`.
- `internal/render`: krusty, patches and image injection. Keep byte parity with `kustomize build --enable-helm --load-restrictor LoadRestrictionsNone`. The Helm wrapper for `helmLookup` belongs in `cmd/ksync/helmlookup.go`.
- `internal/engine`: warm cache, server-side diff, apply, hooks, prune, namespace creation, health checks and retries. After a timeout or interrupted sync, verify diagnoses with the [diagnostic fixtures](testdata/diagnostics/README.md).
- `internal/loop`: separate build and deploy schedulers. Build eagerly; deploy only after the build and `needs` are ready. Converge immediately, then prompt for interactive changes unless `--auto`. Inject `SyncFunc` and `BuildFunc` so tests need neither Docker nor Kubernetes.
- `internal/schedule`: debounce, one run per app, parallelism, dependency gates, external build blocks and retry backoff. `internal/watch` maps recursive fsnotify events to apps and build entries.
- `internal/ui`: terminal pipeline, non-terminal stream and rebuild picker. Use `ui.WriteLine` with a `ui.Section`; the console adds section spacing. Never print blank lines by hand.
- `internal/leakcheck`: the leak guard described below. [Design records](docs/ADR/) explain package decisions.

## Build and test

Work inside the flake devShell: `nix develop`, or direnv after you copy `.envrc.example` to
`.envrc`. Outside it, the render parity tests skip, because they need the helm and kustomize
binaries.

```bash
just build       # CGO_ENABLED=0 go build → ./ksync
just test        # go test ./..., includes the leak guard
just test-race   # go test -race ./...
just check       # the commit hook's gofmt and vet, plus golangci-lint (advisory, never fails)
just leakcheck   # the leak guard alone
```

The race detector runs automatically only in CI (`ci.yaml`). The commit hook and `just test` run
plain `go test`, so a failure that only `-race` finds stays green until the push fails CI. Before
you push a change to goroutines, channels, `sync.*`, or scheduling, run `just test-race`. For a
race that shows only sometimes, loop the test: `go test -race -run TestX -count=500 ./...`.

The devShell installs git hooks. Every commit runs `just pre-commit` (build, gofmt, vet,
`go test`), so every commit must build and pass. A second hook runs `just nix-build`, but only
when a commit changes `go.mod`, `go.sum`, `flake.nix`, or `flake.lock`. Only those files can break
the Nix build, for example with a stale `vendorHash`. If `nix build` reports a hash mismatch, set
`vendorHash` in `flake.nix` to the `got:` value. CI builds the package on every PR, because
Renovate commits without the hooks.

## Releases

Pushing a `vX.Y.Z` tag publishes a release. The steps and traps are in the `release` skill
([.claude/skills/release/SKILL.md](.claude/skills/release/SKILL.md)).

## Conventions

- Commits use Conventional Commits, in English, one commit per coherent change. Run git write
  commands only when the user or the task's workflow asks for them.
- Commit subjects become the release notes. GoReleaser lists `feat`, `fix`, and `perf` under their
  own headings, drops `docs`, `test`, `chore`, and `ci`, and puts the rest under Other. Give a
  user-facing change a `feat`, `fix`, or `perf` subject.
- **No machine-local or environment leakage. This rule is absolute.** Tracked files (code,
  comments, tests, docs) and commit messages must read the same on every machine. They must not
  reveal anything about the author's clusters or employer.
  - Never write a name that you can see in your kube environment or local checkouts: a namespace,
    cluster, context, node, service, workload, middleware, or product. Never write a cloud ARN,
    account ID, internal hostname, GitHub org, or machine-local path (`/Users/…`, `/home/…`).
  - The rule also covers the tempting cases: a "verified live" note, a test fixture and its
    expected value, a doc example, a benchmark result. To describe a real finding, invent a
    placeholder and use it on both the input side and the expected side.
  - Use these placeholders: `<repo>` for paths, the AWS documentation values (account
    `111122223333`, region `us-west-2`, cluster `prod-cluster`), and invented apps and namespaces
    (`team-a`, `api-b`, `shop`).
  - If you need a real value to reproduce something, keep it in gitignored scratch (`HANDOFF.md`,
    `docs/plans/`).
  - `internal/leakcheck` enforces the rule. It reads the real context, cluster, and namespace
    names and account IDs from your kubeconfig. It fails if one of them is in a committable file,
    untracked files included. It ignores kubeconfig names shorter than 5 characters and generic
    names such as `docker-desktop`, `kind`, and `k3s`. Put names that a kubeconfig cannot show
    (internal product or service names) in the gitignored `.leakcheck` file, copied from
    `.leakcheck.example`. Pass one-off names in `KSYNC_LEAKCHECK_EXTRA`.
  - With no kubeconfig names and no extra names, the leak guard skips. CI has neither, so only a
    local run catches a leak. Run `just leakcheck` before you commit notes or fixtures.
- ADRs are named `YYYYMMDD-title.md` and start from `docs/ADR/_template.md`. To supersede an ADR
  fully, rename it with a leading `_`, set `status: superseded`, and start it with a
  "Superseded by X" note. A partly superseded ADR keeps its name and gets a note inside. Cite a
  renamed ADR by its `_` name. Before design work, read
  [why ksync exists (build vs. buy)](docs/ADR/20260612-build-vs-buy-tool-landscape.md) and the
  [ArgoCD contract](docs/argocd-parity.md).
- A design decision goes in an ADR. A code comment explains a local WHY at that spot in the code:
  a decision that is not obvious, or a hidden constraint. Never narrate WHAT. If a reader can
  infer a comment from the code, delete the whole comment.
- Use TDD for pure logic (render orchestration, dirty-set mapping, scheduling). Use fixtures where
  you can.
