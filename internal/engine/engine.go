// Package engine isolates gitops-engine and owns the warm cache and prune boundary.
// See docs/ADR/20260612-gitops-engine-and-prune-safety.md.
package engine

import (
	"fmt"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/engine"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/tracing"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	// TrackingLabel identifies the managing app by its value.
	TrackingLabel = "ksync.dev/app"
	fieldManager  = "ksync"
)

// Keep the app name in the cache so ownership checks need no manifest.
type resourceInfo struct {
	app string
}

// Deleting a Namespace or CRD can cascade to resources owned by other apps.
func appManaged(app string) func(*cache.Resource) bool {
	return func(r *cache.Resource) bool {
		info, ok := r.Info.(*resourceInfo)
		if !ok || info.app != app {
			return false
		}
		return trackable(r.Ref.GroupVersionKind())
	}
}

func isNamespace(k schema.GroupVersionKind) bool {
	return k.Group == "" && k.Kind == "Namespace"
}

func trackable(k schema.GroupVersionKind) bool {
	return !isNamespace(k) && !kube.IsCRDGroupVersionKind(k)
}

type Engine struct {
	clusterCache cache.ClusterCache
	stop         engine.StopFunc
	cfg          *rest.Config
	kubectl      kube.Kubectl
	kclient      kubernetes.Interface
	log          logr.Logger
}

// New requires a named context, never current-context. Reuse the engine across syncs:
// its cache watches stay open until Close.
func New(kubeContext string, log logr.Logger) (*Engine, error) {
	cfg, err := RESTConfig(kubeContext)
	if err != nil {
		return nil, err
	}
	clusterCache := cache.NewClusterCache(cfg,
		cache.SetLogr(log),
		cache.SetPopulateResourceInfoHandler(func(un *unstructured.Unstructured, _ bool) (any, bool) {
			app := un.GetLabels()[TrackingLabel]
			// Untracked CRDs still need health polls without a GET per poll.
			return &resourceInfo{app: app}, app != "" || kube.IsCRD(un)
		}),
	)
	// Run warms the cache and returns its invalidation function for Close.
	gitopsEngine := engine.NewEngine(cfg, clusterCache, engine.WithLogr(log))
	stop, err := gitopsEngine.Run()
	if err != nil {
		return nil, fmt.Errorf("starting gitops engine: %w", err)
	}
	kclient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building kubernetes client: %w", err)
	}
	return &Engine{
		clusterCache: clusterCache,
		stop:         stop,
		cfg:          cfg,
		// NewEngine does not expose its default kubectl client.
		kubectl: &kube.KubectlCmd{Log: log, Tracer: tracing.NopTracer{}},
		kclient: kclient,
		log:     log,
	}, nil
}

// Close stops the cluster cache watches.
func (e *Engine) Close() {
	e.stop()
}
