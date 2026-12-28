package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
	sync "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/hook"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube/kubetest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/client-go/rest"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
)

// Retry depends on gitops-engine behavior that can change without breaking its Go API.

const (
	contractName      = "shop"
	contractNamespace = "team-a"
)

// The stock mock returns fresh operations, so the test cannot observe which tasks it applied.
type recordingKubectl struct {
	*kubetest.MockKubectlCmd
	ops kube.ResourceOperations
}

func (k *recordingKubectl) ManageResources(*rest.Config) (kube.ResourceOperations, func(), error) {
	return k.ops, func() {}, nil
}

// The engine constructs its own discovery client to validate tasks before applying them.
func discoveryServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The engine reads a newly created PreSync Namespace through its own dynamic client.
		if r.URL.Path == "/api/v1/namespaces/"+contractNamespace {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(metav1.PartialObjectMetadata{
				TypeMeta:   metav1.TypeMeta{Kind: "Namespace", APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{Name: contractNamespace},
			})
			return
		}
		if r.URL.Path == "/api/v1" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(&metav1.APIResourceList{
				TypeMeta:     metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"},
				GroupVersion: "v1",
				APIResources: []metav1.APIResource{{
					Name:       "pods",
					Namespaced: true,
					Kind:       "Pod",
					Verbs:      []string{"get", "list", "watch", "create", "update", "patch", "delete"},
				}, {Name: "namespaces", Kind: "Namespace", Verbs: []string{"get", "create", "patch"}}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func contractPod() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]any{"name": contractName, "namespace": contractNamespace},
		"spec": map[string]any{
			"containers": []any{map[string]any{"name": "app", "image": "example.com/shop:dev"}},
		},
	}}
}

// The engine matches a carried result to its task by resource key.
func contractKey() kube.ResourceKey {
	return kube.NewResourceKey("", "Pod", contractNamespace, contractName)
}

func completedUnsuccessful() common.ResourceSyncResult {
	return common.ResourceSyncResult{
		ResourceKey: contractKey(),
		SyncPhase:   common.SyncPhaseSync,
		Status:      common.ResultCodeSyncFailed,
		HookPhase:   common.OperationError,
		Message:     "the server rejected our request (simulated apply failure)",
		Order:       1,
	}
}

func succeededResult() common.ResourceSyncResult {
	return common.ResourceSyncResult{
		ResourceKey: contractKey(),
		SyncPhase:   common.SyncPhaseSync,
		Status:      common.ResultCodeSynced,
		HookPhase:   common.OperationSucceeded,
		Order:       1,
	}
}

func runContractSync(t *testing.T, seeded []common.ResourceSyncResult) (common.OperationPhase, string, bool) {
	t.Helper()
	ops := &kubetest.MockResourceOps{
		Commands: map[string]kubetest.KubectlOutput{
			contractName: {Output: "pod/" + contractName + " serverside-applied"},
		},
	}
	kubectl := &recordingKubectl{MockKubectlCmd: &kubetest.MockKubectlCmd{}, ops: ops}
	// With no live Pod, SSA skips migration. Mock operations handle apply, leaving only discovery.
	cfg := &rest.Config{Host: discoveryServer(t).URL}
	recRes := sync.ReconciliationResult{
		Target: []*unstructured.Unstructured{contractPod()},
		Live:   []*unstructured.Unstructured{nil},
	}
	syncCtx, cleanup, err := sync.NewSyncContext(
		"contract-rev", recRes, cfg, cfg, kubectl, contractNamespace,
		sync.WithServerSideApply(true),
		sync.WithInitialState(common.OperationRunning, "", seeded, metav1.Now()),
	)
	if err != nil {
		t.Fatalf("NewSyncContext: %v", err)
	}
	defer cleanup()

	syncCtx.Sync(t.Context())

	phase, message, _ := syncCtx.GetState()
	applied := ops.GetLastResourceCommand(contractKey()) == "apply"
	return phase, message, applied
}

func TestContract_CompletedUnsuccessfulResultShortCircuits(t *testing.T) {
	phase, message, applied := runContractSync(t, []common.ResourceSyncResult{completedUnsuccessful()})

	if phase != common.OperationFailed {
		t.Errorf("phase = %q, want %q: a carried completed-unsuccessful result must short-circuit to Failed", phase, common.OperationFailed)
	}
	if applied {
		t.Error("apply was invoked: the short-circuit must NOT re-run the failed task")
	}
	// Invalid discovery also yields Failed, but with a different message.
	if !strings.Contains(message, "completed unsuccessfully") {
		t.Errorf("Failed for the wrong reason: message = %q, want the carried failure (%q)", message, "completed unsuccessfully")
	}
}

func TestContract_StrippedResultReRuns(t *testing.T) {
	seeded := stripFailedResults([]common.ResourceSyncResult{completedUnsuccessful()})
	if len(seeded) != 0 {
		t.Fatalf("precondition: stripFailedResults must drop the completed-unsuccessful result, got %d kept", len(seeded))
	}

	phase, _, applied := runContractSync(t, seeded)

	if !applied {
		t.Error("apply was NOT invoked: a stripped (pending) task must be re-applied")
	}
	if phase != common.OperationSucceeded {
		t.Errorf("phase = %q, want %q: the re-applied task should reach Succeeded on a succeeding mock", phase, common.OperationSucceeded)
	}
}

func TestContract_KeptSucceededResultNotReRun(t *testing.T) {
	phase, _, applied := runContractSync(t, []common.ResourceSyncResult{succeededResult()})

	if applied {
		t.Error("apply was invoked: a completed-successful task must NOT be re-run")
	}
	if phase != common.OperationSucceeded {
		t.Errorf("phase = %q, want %q: an all-succeeded operation with no remaining tasks is Succeeded", phase, common.OperationSucceeded)
	}
}

// Dry-run and permission failures can produce SyncFailed with an empty HookPhase.
func TestContract_EmptyHookPhaseResultReRuns(t *testing.T) {
	seeded := common.ResourceSyncResult{
		ResourceKey: contractKey(),
		SyncPhase:   common.SyncPhaseSync,
		Status:      common.ResultCodeSyncFailed,
		HookPhase:   "",
		Order:       1,
	}
	kept := stripFailedResults([]common.ResourceSyncResult{seeded})
	if len(kept) != 1 {
		t.Fatalf("precondition: stripFailedResults must KEEP an empty-HookPhase result (it re-runs on its own), got %d kept", len(kept))
	}

	phase, _, applied := runContractSync(t, kept)

	if !applied {
		t.Error("apply was NOT invoked: a result with empty HookPhase is pending and must re-run")
	}
	if phase != common.OperationSucceeded {
		t.Errorf("phase = %q, want %q: the re-applied task should reach Succeeded on a succeeding mock", phase, common.OperationSucceeded)
	}
}

type podCache struct {
	cache.ClusterCache
	live  func() *unstructured.Unstructured
	extra *unstructured.Unstructured
}

func (podCache) IsNamespaced(schema.GroupKind) (bool, error) { return true, nil }

func (c podCache) GetManagedLiveObjs([]*unstructured.Unstructured, func(*cache.Resource) bool) (map[kube.ResourceKey]*unstructured.Unstructured, error) {
	live := map[kube.ResourceKey]*unstructured.Unstructured{contractKey(): c.live()}
	if c.extra != nil {
		live[kube.GetResourceKey(c.extra)] = c.extra
	}
	return live, nil
}

func podEngine(t *testing.T, live func() *unstructured.Unstructured) *Engine {
	return podEngineWithApply(t, live, nil)
}

func podEngineWithApply(t *testing.T, live func() *unstructured.Unstructured, applied *unstructured.Unstructured) *Engine {
	kubectl := (&kubetest.MockKubectlCmd{}).WithGetResourceFunc(func(_ context.Context, _ *rest.Config, gvk schema.GroupVersionKind, _, _ string) (*unstructured.Unstructured, error) {
		if gvk.Kind == "Pod" {
			return applied, nil
		}
		return &unstructured.Unstructured{}, nil
	})
	return &Engine{cfg: &rest.Config{Host: discoveryServer(t).URL}, clusterCache: podCache{live: live}, kubectl: kubectl}
}

type hookKubectl struct {
	*kubetest.MockKubectlCmd
	patch unstructured.Unstructured
}

func (k *hookKubectl) PatchResource(_ context.Context, _ *rest.Config, gvk schema.GroupVersionKind, name, namespace string, pt types.PatchType, patch []byte, _ ...string) (*unstructured.Unstructured, error) {
	if pt != types.MergePatchType || kube.NewResourceKey(gvk.Group, gvk.Kind, namespace, name) != contractKey() {
		return nil, fmt.Errorf("unexpected patch: %s %s %s %s", pt, gvk, namespace, name)
	}
	return &k.patch, json.Unmarshal(patch, &k.patch.Object)
}

func TestDestroyInterruptedHook(t *testing.T) {
	pod := contractPod()
	pod.SetResourceVersion("7")
	pod.SetAnnotations(map[string]string{common.AnnotationKeyHook: "PostSync"})
	pod.SetFinalizers([]string{hook.HookFinalizer, "example.com/cleanup"})
	e := podEngine(t, pod.DeepCopy)
	k := &hookKubectl{MockKubectlCmd: &kubetest.MockKubectlCmd{}}
	e.kubectl = k
	out, err := e.Sync(t.Context(), "shop", nil, SyncOptions{AllowEmpty: true, Prune: true, FailFast: true})
	if err != nil || out.Pruned != 1 || k.patch.GetResourceVersion() != "7" || !slices.Equal(k.patch.GetFinalizers(), []string{"example.com/cleanup"}) {
		t.Errorf("destroy: %+v, %v, finalizer patch: %v", out, err, k.patch.Object)
	}
}

func TestDestroyRetention(t *testing.T) {
	pod := contractPod()
	e := podEngine(t, pod.DeepCopy)
	for _, tc := range []struct {
		annotations map[string]string
		pruned      int
	}{
		{map[string]string{"example.com/note": "keep"}, 1},
		{map[string]string{common.AnnotationKeyHook: "PostSync"}, 1},
		{map[string]string{"helm.sh/hook": "pre-install"}, 1},
		{map[string]string{common.AnnotationKeyHook: "PostSync", common.AnnotationSyncOptions: "Validate=false, Delete=false"}, 0},
		{map[string]string{"helm.sh/hook": "pre-install", "helm.sh/resource-policy": "keep"}, 0},
	} {
		pod.SetAnnotations(tc.annotations)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		results, err := e.Sync(ctx, "shop", nil, SyncOptions{AllowEmpty: true, Prune: true, FailFast: true})
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if results.Pruned != tc.pruned {
			t.Errorf("destroy with %v: %+v", tc.annotations, results)
		}
	}
}

func TestSyncWaitsBetweenWaves(t *testing.T) {
	first := contractPod()
	first.SetAnnotations(map[string]string{"argocd.argoproj.io/sync-wave": "-1"})
	second := contractPod()
	second.SetName("second")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	live := podAtVersion("Succeeded", "9")
	e := podEngineWithApply(t, live.DeepCopy, live)
	dryRuns := 0
	k := e.kubectl.(*kubetest.MockKubectlCmd)
	k.WithManageServerSideDiffDryRunFunc(func(*rest.Config) (diff.KubeApplier, func(), error) {
		return &kubetest.MockKubeApplier{ApplyResourceFunc: func(_ context.Context, obj *unstructured.Unstructured, _ cmdutil.DryRunStrategy, _, _, _ bool, _ string) (string, error) {
			dryRuns++
			b, err := obj.MarshalJSON()
			return string(b), err
		}}, func() {}, nil
	})
	start := time.Now()
	out, err := e.Sync(ctx, "shop", []*unstructured.Unstructured{first, second}, SyncOptions{
		Namespace: contractNamespace, ServerSide: true, FailFast: true,
		OnWait: func([]ResourceStatus) { cancel() },
	})
	if err != context.Canceled || out.Applied != 2 || time.Since(start) < 2*time.Second || dryRuns != 1 {
		t.Errorf("second wave after %v, server comparisons=%d, applied=%d, err=%v", time.Since(start), dryRuns, out.Applied, err)
	}
}

func (c podCache) FindResources(_ string, predicates ...func(*cache.Resource) bool) map[kube.ResourceKey]*cache.Resource {
	pod := c.live()
	r := &cache.Resource{Ref: kube.GetObjectRef(pod), ResourceVersion: pod.GetResourceVersion()}
	for _, match := range predicates {
		if !match(r) {
			return nil
		}
	}
	return map[kube.ResourceKey]*cache.Resource{contractKey(): r}
}

func podAtVersion(phase, version string) *unstructured.Unstructured {
	p := podObj(contractNamespace, contractName, phase, "")
	p.SetResourceVersion(version)
	return p
}

func TestSyncNoOpApplyDoesNotWaitForWatch(t *testing.T) {
	pod := podAtVersion("Succeeded", "9")
	e := podEngineWithApply(t, pod.DeepCopy, pod)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	out, err := e.Sync(ctx, "shop", []*unstructured.Unstructured{contractPod()}, SyncOptions{Namespace: contractNamespace, FailFast: true})
	if err != nil || out.Applied != 1 {
		t.Errorf("no-op apply: %+v, %v", out, err)
	}
}

func TestSyncRejectsPreApplyHealth(t *testing.T) {
	reads := 0
	e := podEngineWithApply(t, func() *unstructured.Unstructured {
		reads++
		if reads == 1 {
			return podAtVersion("Succeeded", "8")
		}
		if reads <= 3 {
			return podAtVersion("Succeeded", "9")
		}
		return podAtVersion("Failed", "11")
	}, podAtVersion("Failed", "10"))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var degraded bool
	_, err := e.sync(ctx, "shop", []*unstructured.Unstructured{contractPod()}, SyncOptions{Namespace: contractNamespace, FailFast: true,
		OnWait: func(p []ResourceStatus) {
			degraded = p[0].Status == "Degraded"
			cancel()
		},
	})
	if !degraded || err != context.Canceled {
		t.Errorf("sync after broken update: degraded=%t, err=%v", degraded, err)
	}
}

func TestAppliedVersionsClusterScoped(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}
	key := kube.NewResourceKey(gvk.Group, gvk.Kind, "", "shops.example.com")
	r := succeededResult()
	r.ResourceKey = key
	r.ResourceKey.Namespace = contractNamespace
	versions, err := appliedVersions(map[kube.ResourceKey]schema.GroupVersionKind{key: gvk}, []common.ResourceSyncResult{r})
	if _, ok := versions[key]; err != nil || !ok {
		t.Errorf("cluster version: %v, %v", versions, err)
	}
}

func TestSyncFailedVersionRead(t *testing.T) {
	for _, scenario := range []string{"retry", "deadline", "cancel", "persistent"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			pod := podAtVersion("Succeeded", "9")
			e := podEngine(t, pod.DeepCopy)
			timeout := 4 * time.Second
			if scenario == "deadline" {
				timeout = 250 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			reads := 0
			e.kubectl = (&kubetest.MockKubectlCmd{}).WithGetResourceFunc(func(ctx context.Context, _ *rest.Config, gvk schema.GroupVersionKind, _, _ string) (*unstructured.Unstructured, error) {
				if gvk.Kind != "Pod" {
					return &unstructured.Unstructured{}, nil
				}
				reads++
				switch scenario {
				case "retry":
					if reads > 1 {
						return pod, nil
					}
				case "cancel":
					cancel()
				case "deadline":
					<-ctx.Done()
				}
				return nil, fmt.Errorf("GET failed")
			})
			out, err := e.Sync(ctx, "shop", []*unstructured.Unstructured{contractPod()}, SyncOptions{Namespace: contractNamespace, FailFast: true})
			switch scenario {
			case "deadline":
				if _, ok := err.(*TimeoutError); !ok {
					t.Errorf("want TimeoutError, got %v", err)
				}
			case "cancel":
				if err != context.Canceled {
					t.Errorf("want cancellation, got %v", err)
				}
			default:
				if err != nil || out.Applied != 1 || reads < 2 {
					t.Errorf("after %d reads: %+v, %v", reads, out, err)
				}
			}
		})
	}
}

func (podCache) GetGVKParser() *managedfields.GvkParser { return nil }

func TestSyncComparisonGate(t *testing.T) {
	for _, scenario := range []string{"fail fast", "deadline", "rejection before deadline", "cancel", "cancel during cleanup", "health timeout"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			pod := podAtVersion("Pending", "9")
			e := podEngineWithApply(t, pod.DeepCopy, pod)
			ops := &kubetest.MockResourceOps{}
			k := &recordingKubectl{MockKubectlCmd: e.kubectl.(*kubetest.MockKubectlCmd), ops: ops}
			e.kubectl = k
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			attempts, cleanups := 0, 0
			k.WithManageServerSideDiffDryRunFunc(func(*rest.Config) (diff.KubeApplier, func(), error) {
				attempts++
				if cleanups != attempts-1 {
					t.Error("previous dry runner still open")
				}
				run := func(_ context.Context, obj *unstructured.Unstructured, _ cmdutil.DryRunStrategy, _, _, _ bool, _ string) (string, error) {
					switch {
					case scenario == "cancel":
						cancel()
					case obj.GetName() == "slow":
						<-ctx.Done()
					case attempts == 1 && scenario != "cancel during cleanup":
						return "", fmt.Errorf("webhook denied")
					case scenario == "deadline":
						<-ctx.Done()
					}
					b, err := obj.MarshalJSON()
					return string(b), err
				}
				return &kubetest.MockKubeApplier{ApplyResourceFunc: run}, func() {
					cleanups++
					if scenario == "cancel during cleanup" {
						cancel()
					}
				}, nil
			})
			var events []RetryEvent
			target := []*unstructured.Unstructured{contractPod()}
			extra := contractPod()
			switch scenario {
			case "fail fast":
				extra.SetName("new")
				target = append(target, extra)
			case "rejection before deadline":
				extra.SetName("slow")
				e.clusterCache = podCache{live: pod.DeepCopy, extra: extra.DeepCopy()}
				target = append(target, extra)
			}
			out, err := e.Sync(ctx, "shop", target, SyncOptions{
				Namespace: contractNamespace, ServerSide: true, FailFast: scenario == "fail fast",
				OnRetry: func(ev RetryEvent) { events = append(events, ev) },
			})
			if attempts != cleanups || attempts == 0 {
				t.Errorf("attempts=%d cleanups=%d", attempts, cleanups)
			}
			for _, obj := range target {
				if scenario != "health timeout" && ops.GetLastResourceCommand(kube.GetResourceKey(obj)) != "" {
					t.Errorf("applied %s despite failed or interrupted comparison", obj.GetName())
				}
			}
			switch scenario {
			case "fail fast":
				if len(events) != 0 || err == nil || err.Error() != "comparison failed; nothing applied this attempt: /Pod/team-a/shop: webhook denied" {
					t.Errorf("fail fast: %v, %v", events, err)
				}
			case "rejection before deadline":
				timeout, ok := err.(*TimeoutError)
				if !ok || !strings.Contains(timeout.LastFailure, "webhook denied") || len(events) != 0 {
					t.Errorf("rejection before deadline: %v, %v", events, err)
				}
			case "cancel", "cancel during cleanup":
				if err != context.Canceled || len(events) != 0 {
					t.Errorf("cancel: %v, %v", events, err)
				}
			default:
				timeout, ok := err.(*TimeoutError)
				if !ok || attempts != 2 || timeout.Retries != 1 || len(events) == 0 || events[0].NextDelay != time.Second || !strings.Contains(events[0].Reason, "webhook denied") {
					t.Fatalf("attempts=%d, events=%v, err=%v", attempts, events, err)
				}
				if scenario == "deadline" {
					if timeout.LastFailure != events[0].Reason {
						t.Errorf("lost comparison error: %v", err)
					}
				} else if timeout.LastFailure != "" || len(events) != 2 || !events[1].Recovered || out.Applied != 1 {
					t.Errorf("health timeout after recovery: %+v, %v, %v", out, events, err)
				}
			}
		})
	}
}
