package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube/kubetest"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
)

type namespaceAPI struct {
	cache.ClusterCache
	kube.ResourceOperations
	ns, pod *unstructured.Unstructured
	writes  int
}

func (a *namespaceAPI) IsNamespaced(gk schema.GroupKind) (bool, error) {
	return gk.Kind != "Namespace", nil
}

func (a *namespaceAPI) GetManagedLiveObjs(target []*unstructured.Unstructured, _ func(*cache.Resource) bool) (map[kube.ResourceKey]*unstructured.Unstructured, error) {
	live := map[kube.ResourceKey]*unstructured.Unstructured{}
	for _, obj := range target {
		if obj.GetKind() == "Namespace" && a.ns != nil {
			live[kube.GetResourceKey(obj)] = a.ns
		}
	}
	if a.pod != nil {
		live[contractKey()] = a.pod
	}
	return live, nil
}

func (a *namespaceAPI) namespace(name string) (*unstructured.Unstructured, error) {
	if a.ns == nil || a.ns.GetName() != name {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
	}
	return a.ns, nil
}

func (a *namespaceAPI) ApplyResource(_ context.Context, obj *unstructured.Unstructured, dryRun cmdutil.DryRunStrategy, _, _, _ bool, _ string) (string, error) {
	if obj.GetKind() == "Namespace" {
		if dryRun == cmdutil.DryRunNone {
			a.ns = obj.DeepCopy()
			a.writes++
		}
	} else if _, err := a.namespace(obj.GetNamespace()); err != nil {
		return "", err
	} else if dryRun == cmdutil.DryRunNone {
		a.pod = podAtVersion("Succeeded", "1")
	}
	return "", nil
}

func (a *namespaceAPI) engine(t *testing.T) *Engine {
	k := (&kubetest.MockKubectlCmd{}).WithGetResourceFunc(func(_ context.Context, _ *rest.Config, _ schema.GroupVersionKind, name, _ string) (*unstructured.Unstructured, error) {
		return a.namespace(name)
	})
	return &Engine{cfg: &rest.Config{Host: discoveryServer(t).URL}, clusterCache: a, kubectl: &recordingKubectl{k, a}}
}

func TestSyncMissingNamespace(t *testing.T) {
	for _, tc := range []struct {
		destination   string
		create        bool
		writes, hints int
	}{
		{contractNamespace, false, 0, 1},
		{"shop", true, 1, 0},
	} {
		t.Run(tc.destination, func(t *testing.T) {
			t.Parallel()
			api := &namespaceAPI{}
			e := api.engine(t)
			var retry RetryEvent
			opts := SyncOptions{Namespace: tc.destination, CreateNamespace: tc.create, OnRetry: func(ev RetryEvent) { retry = ev }}
			ctx, cancel := context.WithTimeout(t.Context(), 750*time.Millisecond)
			defer cancel()
			_, err := e.Sync(ctx, "shop", []*unstructured.Unstructured{contractPod()}, opts)
			timeout, ok := err.(*TimeoutError)
			if !ok || api.writes != tc.writes || retry.Retries == 0 || timeout.LastFailure != retry.Reason || !strings.Contains(retry.Reason, `namespaces "team-a" not found`) {
				t.Fatalf("namespace writes=%d, retry=%+v, err=%v", api.writes, retry, err)
			}
			if tc.create && api.ns.GetName() != tc.destination {
				t.Errorf("created %q, want %q", api.ns.GetName(), tc.destination)
			}
			for _, part := range []string{"createNamespace: true", "ksync.yaml", "kind: Namespace"} {
				if strings.Count(retry.Reason, part) != tc.hints {
					t.Errorf("want %d occurrences of %q in %q", tc.hints, part, retry.Reason)
				}
			}
		})
	}
}

func TestSyncDestinationNamespace(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		create, existing, declared bool
		writes                     int
	}{
		{"create", true, false, false, 1},
		{"existing", true, true, false, 0},
		{"manifest", true, false, true, 1},
		{"manifest without opt-in", false, false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api := &namespaceAPI{}
			e := api.engine(t)
			ns := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": contractNamespace},
			}}
			target := []*unstructured.Unstructured{contractPod()}
			if tc.existing {
				api.ns = ns
			}
			if tc.declared {
				ns.SetLabels(map[string]string{"owner": "shop"})
				target = append(target, ns)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err := e.Sync(ctx, "shop", target, SyncOptions{Namespace: contractNamespace, CreateNamespace: tc.create, FailFast: true})
			if err != nil || api.pod == nil || api.writes != tc.writes {
				t.Fatalf("namespace writes=%d, want %d; pod applied=%t, err=%v", api.writes, tc.writes, api.pod != nil, err)
			}
			if api.ns.GetLabels()[TrackingLabel] != "" || (tc.declared && api.ns.GetLabels()["owner"] != "shop") {
				t.Errorf("namespace labels: %v", api.ns.GetLabels())
			}
		})
	}
}
