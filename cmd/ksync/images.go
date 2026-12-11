package main

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/distribution/reference"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"

	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/engine"
	"github.com/motoki317/ksync/internal/render"
)

func runImages(path, kctx *string, live, offline *bool, maxParallel *int, names, profiles []string) error {
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	apps, err := cfg.Select(names, profiles)
	if err != nil {
		return err
	}
	kubeContext, err := renderContext(cfg, *kctx, *offline && !*live)
	if err != nil {
		return err
	}

	images := newImageSet(nil)

	renderOpts, cleanup, err := renderOptions(kubeContext, *offline)
	if err != nil {
		return err
	}
	defer cleanup()
	r := render.New(renderOpts)
	lookup := render.NewVarLookup(cfg.Dir())
	// Workers return private results. Only the merge after they finish writes the shared image set.
	type appResult struct {
		refs       []string
		namespaces []string
	}
	rendered, err := renderConcurrently(apps, *maxParallel, func(app config.App) (appResult, error) {
		res, err := r.RenderApp(app, lookup)
		if err != nil {
			return appResult{}, fmt.Errorf("app %s: %w", app.Name, err)
		}
		ns := map[string]struct{}{}
		collectNamespaces(ns, res.Objects, app.Namespace)
		nsList := make([]string, 0, len(ns))
		for n := range ns {
			nsList = append(nsList, n)
		}
		return appResult{refs: appImageRefs(cfg, app, res.Images()), namespaces: nsList}, nil
	})
	if err != nil {
		return err
	}
	namespaces := map[string]struct{}{}
	for _, ar := range rendered {
		for _, ref := range ar.refs {
			images.add(ref)
		}
		for _, n := range ar.namespaces {
			namespaces[n] = struct{}{}
		}
	}

	if *live {
		ctx, stop := signalContext()
		defer stop()
		if err := addLiveImages(ctx, kubeContext, namespaces, cfg, images); err != nil {
			return err
		}
	}

	for _, ref := range images.sorted() {
		if _, err := fmt.Fprintln(os.Stdout, ref); err != nil {
			return err
		}
	}
	return nil
}

func appImageRefs(cfg *config.Config, app config.App, refs []string) []string {
	images := newImageSet(appBuiltRepos(app, cfg.NeededBuilds(app)))
	for _, ref := range refs {
		images.add(ref)
	}
	return images.sorted()
}

func builtRepos(cfg *config.Config) map[string]bool {
	built := make(map[string]bool)
	for _, a := range cfg.Apps {
		for repo := range appBuiltRepos(a, nil) {
			built[repo] = true
		}
	}
	return built
}

func appBuiltRepos(app config.App, needed []config.BuildRef) map[string]bool {
	built := make(map[string]bool)
	add := func(image string) {
		if repo, _, ok := normalizeRef(image); ok {
			built[repo] = true
		}
	}
	for _, b := range app.Build {
		add(b.Image)
	}
	for _, ref := range needed {
		add(ref.Image)
	}
	return built
}

func collectNamespaces(into map[string]struct{}, objs []*unstructured.Unstructured, fallback string) {
	for _, obj := range objs {
		if ns := obj.GetNamespace(); ns != "" {
			into[ns] = struct{}{}
		}
	}
	if fallback != "" {
		into[fallback] = struct{}{}
	}
}

// Controllers can create pods with images absent from the rendered manifests.
func addLiveImages(ctx context.Context, kubeContext string, namespaces map[string]struct{}, cfg *config.Config, images *imageSet) error {
	restCfg, err := engine.RESTConfig(kubeContext)
	if err != nil {
		return err
	}
	client, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("building kubernetes client: %w", err)
	}
	for ns := range namespaces {
		pods, err := client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("listing pods in %s: %w", ns, err)
		}
		addPodImages(images, cfg, pods.Items)
	}
	return nil
}

// Read spec refs because the runtime can replace tags with digests in status.
func addPodImages(images *imageSet, cfg *config.Config, pods []corev1.Pod) {
	// Namespace-wide pod queries need the build filter from all apps.
	live := newImageSet(builtRepos(cfg))
	for _, pod := range pods {
		for _, c := range pod.Spec.InitContainers {
			live.add(c.Image)
		}
		for _, c := range pod.Spec.Containers {
			live.add(c.Image)
		}
		for _, c := range pod.Spec.EphemeralContainers {
			live.add(c.Image)
		}
	}
	for _, ref := range live.sorted() {
		images.add(ref)
	}
}

type imageSet struct {
	built map[string]bool
	refs  map[string]struct{}
}

func newImageSet(built map[string]bool) *imageSet {
	return &imageSet{built: built, refs: map[string]struct{}{}}
}

func (s *imageSet) add(ref string) {
	repo, full, ok := normalizeRef(ref)
	if !ok || s.built[repo] {
		return
	}
	s.refs[full] = struct{}{}
}

func (s *imageSet) sorted() []string {
	out := make([]string, 0, len(s.refs))
	for ref := range s.refs {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

// Match containerd's stored names so callers can compare refs directly.
func normalizeRef(ref string) (repo, full string, ok bool) {
	named, err := reference.ParseNormalizedNamed(strings.TrimSpace(ref))
	if err != nil {
		return "", "", false
	}
	return named.Name(), reference.TagNameOnly(named).String(), true
}
