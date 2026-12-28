package main

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

const rootLong = `ksync is a local-development sync loop for Kubernetes.

It watches local kustomize directories, called apps. When an app changes, ksync syncs
it to a local cluster: it renders the manifests, diffs them against the cluster,
applies the changes, and waits until the resources are healthy. A sync follows the
ArgoCD rules for hooks, sync waves, and prune (ksync deletes the resources that you
removed from the manifests). ksync can also build images from source and redeploy them.

The commands act on the selected apps. These are the apps that you name. With no
names, they are the apps without profiles, plus the apps in an active profile.

Before your first live command, check the context allowlist ('ksync help config')
and the ownership and prune rules ('ksync help strategy').

  1. Write a ksync.yaml.    See 'ksync help config' and 'ksync help builds' for fields.
  2. ksync diff             Preview what a sync changes.
  3. ksync sync             Sync once.
  4. ksync watch            Sync again on every change.`

const watchLong = `Sync the selected apps once, then sync each app again when its files change. If the
source of a built image changes, watch rebuilds the image first.

On a terminal, watch asks what to rebuild or redeploy after each change. With --auto,
or without a terminal, watch does not ask.

A failed sync does not stop watch. If an app is not healthy within --timeout, watch
prints diagnostics, then retries the app with a growing delay.

See 'ksync help builds' and 'ksync help strategy'.`

const watchExample = `  ksync watch                # sync, then watch for changes
  ksync watch web api        # only these two apps
  ksync watch --auto         # act on every change without asking`

const syncLong = `Sync the selected apps once, then exit. An app with build entries builds its images
first.

Apps run in parallel. An app starts only after the apps it needs are healthy. If one
app fails, sync stops the other apps and exits with an error.

If an app is not healthy within --timeout, sync fails and prints diagnostics: the
resources that are not healthy, their warning events, and pod logs. To stop a stuck
sync early and print the same diagnostics, press Ctrl-C.

See 'ksync help strategy' and 'ksync help hooks'.`

const syncExample = `  ksync sync                                  # sync once
  ksync sync -p debug                         # also sync apps in the debug profile
  ksync sync web                              # only the web app
  ksync sync --force                          # run hooks again, even with no change
  ksync sync --image ghcr.io/app/api=pr-42    # deploy tag pr-42 of api, no build`

const diffLong = `Preview a sync: print a unified YAML diff for each resource that a sync creates,
updates, or prunes. diff changes nothing. Secret values are masked.

diff renders like sync, with the same patches and image overrides. It does not build,
so a built image keeps the dev tag that the cluster runs now.

See 'ksync help strategy' for how ksync computes the diff.`

const diffExample = `  ksync diff             # preview the changes
  ksync diff web api     # only these apps`

const renderLong = `Print the rendered manifests of the selected apps to stdout. Status goes to stderr, so
'ksync render web > web.yaml' writes clean YAML.

render applies patches but does not build, so a built image shows the ref from the
manifests, not a dev tag.

An app with helmCharts needs the cluster: charts render for its Kubernetes version and
API versions. An app without charts needs no cluster.`

const renderExample = `  ksync render web > web.yaml`

const imagesLong = `Print the images that the selected apps deploy, one per line, sorted and unique. Each
is a full reference as containerd stores it (docker.io/library/redis:7, not redis:7),
so a cache or pre-pull tool can match the lines as plain strings.

A ref to an image that ksync builds is left out when the ref is in the app that builds
the image, or in an app that lists that app in needs. ksync deploys a dev tag in its
place, which no registry has, unless the app that builds the image is not selected and
does not run one ('ksync help builds').

--live adds the images of the pods in the namespaces of the apps, except the images
that ksync builds. This catches images that an operator picks and the manifests never
name.`

const imagesExample = `  ksync images          # the images that the apps deploy
  ksync images --live   # also the images of running pods`

const destroyLong = `Delete every resource that ksync tracks (label ksync.dev/app) for the selected apps,
in reverse needs order. destroy stops at the first app that fails. Without --yes, it
prints the apps and the context, and deletes nothing.

destroy keeps namespaces, CustomResourceDefinitions, and resources annotated with
argocd.argoproj.io/sync-options: Delete=false or helm.sh/resource-policy: keep.`

const destroyExample = `  ksync destroy web          # print what it targets, delete nothing
  ksync destroy web --yes    # delete the resources of web
  ksync destroy -p '*' --yes # delete the resources of every app`

//go:embed topics/config.md
var configTopic string

//go:embed topics/builds.md
var buildsTopic string

const strategyTopic = `## Sync phases
  Phase    Default                                   To change it
  Render   helm template, for the cluster's          helmLookup: true (per app)
           Kubernetes version and API versions
  Diff     dry-run apply on the apiserver            --client-diff (per run)
  Apply    server-side apply                         ServerSideApply=false in the
                                                     argocd.argoproj.io/sync-options
                                                     annotation (per resource)
  Prune    delete tracked resources that are no      --prune=false (per run)
           longer rendered

## Safety
  - ksync labels each resource that it applies with ksync.dev/app: <app>. Prune and
    destroy touch only resources with that label.
  - The label holds only the app name, and prune matches it in the whole cluster. Two
    ksync.yaml files with the same app name on one cluster prune each other's
    resources. Before you rename an app, destroy it, or its old resources stay behind.
  - ksync takes over an existing resource with the same kind, namespace, and name, for
    example one from an earlier helm or kubectl deploy. It applies over it and adds its
    label.
  - ksync creates a missing namespace only for an app with createNamespace: true, and only
    the app's own one. Declare any other with a kind: Namespace manifest.
  - ksync never labels, prunes, or deletes a Namespace or a CustomResourceDefinition,
    because that also deletes everything in the namespace or of that kind.
  - If an app renders nothing but still owns live resources, the sync fails instead of
    pruning them all.

## Retries
  A sync retries until the app is healthy or --timeout runs out, and prints each failure
  and recovery. So a CRD that is still registering, or a webhook that is not serving
  yet, heals by itself.

  If the diff fails for one resource, for example because it changes an immutable field,
  that attempt applies nothing.

─── Advanced ──────────────────────────────────────────────

## helmLookup: true (per app)
  As in ArgoCD, the helm function lookup returns nothing, without an error. With
  helmLookup, helm renders with --dry-run=server, and lookup reads the cluster. The
  cluster must then know every kind: a chart that ships a CRD and resources of that kind
  fails with "no matches for kind" until the CRD exists.

## --client-diff (per run)
  By default, the diff is a dry-run apply on the apiserver. It returns the object that
  the apiserver would store, so fields that the apiserver sets or drops are not drift.
  --client-diff diffs in-process. It is faster, but diff then shows such fields as a
  change, and sync applies them every time. It also misses changes that the apiserver
  rejects: sync then applies the other resources and fails.

## Output
  Set NO_COLOR to a non-empty value to turn color off.`

const hooksTopic = `ksync follows ArgoCD hook and sync-wave rules, not Helm rules. They apply to every
rendered resource, from a chart or from plain YAML.

A sync wave is an ordering group, set with argocd.argoproj.io/sync-wave (default 0).
ksync applies the waves from the lowest number up. It waits until one wave is healthy
before it applies the next.

  - The hook type comes from argocd.argoproj.io/hook, else from helm.sh/hook. A Helm
    crd-install hook is a normal resource.
  - pre-install and pre-upgrade become PreSync. post-install and post-upgrade become
    PostSync, which runs after the main resources are healthy.
  - A resource with only other helm.sh/hook values (test, rollback, and delete hooks)
    is never applied.
  - helm.sh/hook-weight is the sync wave when argocd.argoproj.io/sync-wave is absent.
  - helm.sh/hook-delete-policy maps to the ArgoCD policy (default BeforeHookCreation).

Hooks run on every sync that changes something, not only on install. A sync with no
change skips them, with two exceptions. If a hook is still failed from an earlier sync,
all hooks run again. --force always runs them all. Use it after a sync that timed out
or that you stopped before its hooks ran.`

const troubleshootingTopic = `## sync of "<app>" timed out
  The app was not healthy within --timeout. Start with the last failure and the
  resources that the message names, then the Diagnostics block (warning events, pod
  logs). Common causes: a CRD that is never installed, a webhook that never starts, or a
  workload stuck in ErrImagePull or CrashLoopBackOff. If the app is only slow, raise
  --timeout.

## HorizontalPodAutoscaler is Degraded
  It cannot read metrics. Install a metrics server in the cluster, or leave the
  HorizontalPodAutoscaler out of the local manifests.

## "comparison failed; nothing applied this attempt"
  The apiserver rejected a change to the resources that the message names. 'ksync diff'
  prints the same errors without this prefix. Fix the
  manifests. For an immutable field, such as the roleRef of a RoleBinding or the template
  of a Job, delete the resource with kubectl, then sync again. If a new version of a CRD
  adds the field that is "not declared in schema", run 'ksync sync --client-diff' once.
  The argocd.argoproj.io/sync-options Replace=true,Force=true also need --client-diff.

## namespaces "<name>" not found
  For the app's own namespace, set createNamespace: true on the app in ksync.yaml. For
  another one, add a kind: Namespace manifest to the app, or list the app that creates it
  in needs.

## A resource is Suspended
  The sync waits until it resumes. If it is suspended on purpose, annotate it with
  argocd.argoproj.io/ignore-healthcheck: "true".

## A chart value is empty that should come from the cluster
  The chart uses the helm function lookup. Set helmLookup: true on the app.

## Pods of a built image show ErrImagePull
  Check the exact image ref in the pod. For a dev tag, check that imageLoad put it in
  the cluster's image store if the cluster does not share Docker's store. For another
  tag, check --image, KSYNC_IMAGE_OVERRIDES, and builds in this app and its direct
  needs. Can the cluster pull that ref or find it locally? See 'ksync help builds'.

## Pods restart on every rebuild, with no source change
  The same content keeps the same dev tag. A restart means that the build puts something
  new into the image each time, often a timestamp or a random value in a layer or label.
  Make that part reproducible.

## watch does not pick up a change
  watch reads ksync.yaml once, at start. After you edit ksync.yaml, restart watch.

  watch sees each app directory, the paths that its kustomization references, and each
  build context (or its watch paths), minus .dockerignore and watchIgnore. For other
  changes, run 'ksync sync'.

## The first sync is slow
  At start, ksync lists the cluster once to fill its cache. Later syncs in one watch
  reuse it. Each 'ksync sync' fills it again.`

// Cobra needs a runnable command to list a guide in the topics group.
func helpTopic(name, short, long string) *cobra.Command {
	long = strings.TrimSpace(long)
	cmd := &cobra.Command{
		Use:     name,
		Short:   short,
		Long:    long,
		GroupID: groupTopics,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), long)
			return err
		},
	}
	// Topic help omits the command trailer so all three ways to open a guide agree.
	cmd.SetHelpFunc(func(c *cobra.Command, _ []string) {
		_, _ = fmt.Fprintln(c.OutOrStdout(), c.Long)
	})
	return cmd
}

func helpTopics() []*cobra.Command {
	return []*cobra.Command{
		helpTopic("config", "write ksync.yaml: apps, contexts, profiles, patches", configTopic),
		helpTopic("builds", "build images from source and load them into the cluster", buildsTopic),
		helpTopic("strategy", "how a sync renders, diffs, applies, and prunes", strategyTopic),
		helpTopic("hooks", "ArgoCD hooks and sync waves", hooksTopic),
		helpTopic("troubleshooting", "common problems and their fixes", troubleshootingTopic),
	}
}
