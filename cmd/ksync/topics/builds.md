# Build and deploy images

## Build an image from source

Add a build to the app that owns the image. Only one app can build each image.

```yaml
build:
  - image: ghcr.io/app/api
    context: src/api
```

On a source change, watch builds the image and syncs the app with a `ksync-<hash>` dev
tag. Identical image content keeps the tag, so pods do not restart. ksync changes
`imagePullPolicy: Always` to `IfNotPresent` on built images because no registry has the
dev tag.

## Load images into a cluster

Docker Desktop can use the local Docker image store. Other clusters, including kind,
k3d, k3s, minikube and remote clusters, have separate stores. If a pod reports
`ErrImagePull` for a dev tag, configure a top-level loader for that store:

```yaml
imageLoad:
  command: k3d image import --cluster dev $KSYNC_IMAGES
  # kind:     kind load docker-image --name dev $KSYNC_IMAGES
  # k3s:      docker save $KSYNC_IMAGES | k3s ctr -n k8s.io images import -
  # registry: for i in $KSYNC_IMAGES; do docker push "$i" || exit 1; done
```

## Share an image between apps

To use the image that `api` builds in a Job that loads test data, list `api` as a direct
dependency. The Job’s app syncs after `api` is healthy.

```yaml
- name: testdata
  path: apps/testdata
  needs:
    - api
```

For each image built by `api`, `testdata` deploys the first available ref:

1. The `--image` or `KSYNC_IMAGE_OVERRIDES` override.
2. The dev tag built by `api` if it is selected.
3. If `api` is not selected, its live dev tag if its resources agree on one.
4. The ref in the `testdata` manifests.

An app that needs only `testdata` does not inherit tags from `api`. When the dev tag
changes, watch syncs `testdata` again after `api` is healthy if its manifests use the
image. If `api` is not selected, watch reads its live tag only at startup.

## Build several images with one command

Give the group members the same context and a common group name. This example assumes
that the last part of each image name is its bake target.

```yaml
buildGroups:
  - name: services
    command: |
      sets= targets=
      for ref in $KSYNC_IMAGES; do
        t=${ref##*/}; t=${t%:ksync-build}
        sets="$sets --set $t.tags=$ref"; targets="$targets $t"
      done
      docker buildx bake --load $sets $targets
apps:
  - path: apps/shop
    build:
      - image: ghcr.io/app/api
        context: .
        group: services
      - image: ghcr.io/app/web
        context: .
        group: services
```

## Deploy a prebuilt tag

Run `ksync sync --image ghcr.io/app/api=pr-42`. The cluster must already have the ref or
be able to pull it: ksync skips the build and loader. REF in `IMAGE=REF` can be a tag,
`name:tag`, `name@digest`, or `@digest`. An override for an image that no app builds is
ignored.

Sync and diff keep the override for the whole run. Watch keeps it until the first source
edit, then builds as usual. If the producer is not selected, watch keeps the override
for the whole session. See `ksync sync -h`, `ksync diff -h`, or `ksync watch -h` for
flag syntax.

## Build reference

### apps.build.image

Required image name after any Kustomize image rewrite, without a tag.

### apps.build.context

Required build context directory, relative to the config file.

### apps.build.name

Unique label within the app for progress and selection. Defaults to the last part of the
image name.

### apps.build.dockerfile

Dockerfile path relative to the context. Defaults to `Dockerfile`.

### apps.build.watch

Paths relative to the context that trigger a rebuild. Defaults to the context.
`<Dockerfile>.dockerignore`, when present, replaces the context’s `.dockerignore`.
Ignored files do not trigger rebuilds, except the Dockerfile and active ignore file.

### apps.build.watchIgnore

Paths that remain in the build but do not trigger rebuilds, in `.dockerignore` syntax.
Use this for outputs a host compiler writes into the context.

### apps.build.command

Shell command to run in the context directory instead of `docker build`. It must tag the
result as `$KSYNC_IMAGE`; ksync then assigns the dev tag. Commands in `ksync.yaml` run
with `sh -c`.

### apps.build.group

Group that builds this image instead of `command` or `dockerfile`.

### buildGroups.name

Required name referenced by member builds’ `group` field.

### buildGroups.command

Required command in the shared context. Tag each requested image with its temporary ref
from `$KSYNC_IMAGES`; ksync then assigns the dev tags.

### buildGroups.parallel

Permit overlapping invocations of the group. Defaults to false, even across apps. Enable
only for concurrency-safe commands.

### imageLoad.command

Shell command to import final dev tags after a build. ksync loads only images not
already loaded by this process. A new `ksync sync` loads its images again.

## Environment reference

### KSYNC_IMAGE_OVERRIDES

Default `IMAGE=REF` pairs, separated by spaces or newlines. For the same image,
`--image` wins.

### KSYNC_CONTEXT

Selected kubectl context supplied to build and load commands.

### KSYNC_IMAGE

Temporary `<image>:ksync-build` ref in a single-image build command; the first final ref
in a load command.

### KSYNC_IMAGES

Newline-separated refs. In a group command these are the temporary refs of members
needing a rebuild. In a load command they are the final dev tags to import.
