# Configure an app

## Select apps and a context

Put `ksync.yaml` in your working directory, or point `-f` at it. Paths and build
contexts are relative to that file. Unknown keys are errors.

```yaml
allowedContexts:
  - docker-desktop

apps:
  - path: apps/web            # app name "web", from the directory

  - name: api
    path: apps/api
    namespace: shop
    createNamespace: true
    needs:
      - db
    build:
      - image: ghcr.io/app/api
        context: src/api

  - name: db
    path: apps/postgres
    namespace: shop
    createNamespace: true
```

With this file, `ksync diff` targets `docker-desktop`. For a live run you need a local
cluster and its kubectl context. Kustomize is built in. Install Helm 3.17 or later on
PATH for `helmCharts`, and Docker if you build images.

## Select a profile or a single app

Give optional apps a profile such as `debug`. Run `ksync sync -p debug` to select those
apps along with apps without profiles. Every selected app’s needs must also be selected,
or the command fails before contacting the cluster.

To sync just one app, run `ksync sync api`. Naming apps ignores profiles and does not
select their dependencies. Sync prints a reminder that those dependencies should already
be deployed. Leaving an app out never deletes its resources; use `ksync destroy` for
that.

## Patch a machine-specific path

Add this to the app to set a host path after rendering. Choose a target that matches
exactly one object.

```yaml
patches:
  - target:
      kind: Deployment
      name: cache
    patch: |
      - op: replace
        path: /spec/template/spec/volumes/0/hostPath/path
        value: ${HOME}/.cache/web
```

## Configuration reference

### allowedContexts

Required list of permitted kubectl contexts. With one non-glob entry, ksync selects it
automatically. Otherwise pass `--context` matching an entry. ksync never chooses the
kubeconfig’s current context. Shell globs such as `k3s-*` match a family of clusters;
`*` permits any context whose name contains no `/`. Keep the allowlist narrow.

### apps

Required list of apps.

### apps.path

Required directory containing a kustomization file.

### apps.name

Unique app name and tracking label value. Defaults to the directory name.

### apps.namespace

Default namespace for resources without one.

### apps.createNamespace

At the start of a sync, create `apps.namespace` if it is missing, like the ArgoCD sync
option `CreateNamespace=true`. The default is false. ksync never deletes a namespace.

### apps.needs

Apps that must be healthy before this app syncs. Their builds can supply dev tags (see
`ksync help builds`).

### apps.profiles

Optional profile names used when no apps are named on the command line.

### apps.build

Images to build from local source. See `ksync help builds` for the build fields.

### apps.helmLookup

Let the Helm function `lookup` read the cluster. The default is false, and `lookup`
returns nothing. See `ksync help strategy`.

### apps.patches

Post-render edits, applied before image injection.

### apps.patches.target

Literal selector. Exactly one rendered object must match.

### apps.patches.target.kind

Required resource kind.

### apps.patches.target.name

Required metadata name.

### apps.patches.target.group

Optional API group.

### apps.patches.target.version

Optional API version.

### apps.patches.target.namespace

Optional rendered namespace, not the app’s default namespace.

### apps.patches.patch

Block string containing a list of RFC 6902 operations. Only operation values expand
variables, never paths. `${VAR}` reads the environment and fails if unset.
`${VAR:-default}` substitutes the default when unset or empty. `$$` is a literal dollar
sign.

### imageLoad

Optional loader for clusters that cannot use the local Docker store. See `ksync help
builds` for its command.

### buildGroups

Optional named groups of images built by one command. See `ksync help builds` for the
group fields.

## Environment reference

### KUBECONFIG

Kubernetes client configuration for cluster access. Setting it does not bypass
`allowedContexts`.

### KSYNC_PROFILES

Default active profiles, separated by commas. Any `-p` replaces this default; `-p ''`
activates none.

### KSYNC_WORKDIR

Built-in patch variable, not a shell setting: `${KSYNC_WORKDIR}` expands to the
directory containing the config file.
