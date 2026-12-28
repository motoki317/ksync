package engine

import (
	"errors"
	"strings"
	"testing"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func hookPod(ns, name, phase string) *unstructured.Unstructured {
	p := podObj(ns, name, phase, "")
	p.SetAnnotations(map[string]string{"argocd.argoproj.io/hook": "PostSync"})
	return p
}

func configMap(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": name, "namespace": ns},
	}}
}

func TestPendingLines_GatesOnTargetHealthAndPresence(t *testing.T) {
	healthy := podObj("api-b", "ready-1", "Succeeded", "")
	progressing := podObj("api-b", "starting-2", "Pending", "")
	settings := configMap("api-b", "settings")
	missing := podObj("api-b", "not-observed-3", "Succeeded", "")

	lives := map[kube.ResourceKey]*unstructured.Unstructured{
		kube.GetResourceKey(healthy):     healthy,
		kube.GetResourceKey(progressing): progressing,
		kube.GetResourceKey(settings):    settings,
	}
	target := []*unstructured.Unstructured{healthy, progressing, settings, missing}

	got := statusLines(pending(appHealth, target, lives))
	if len(got) != 2 {
		t.Fatalf("pendingLines = %v, want exactly the Progressing and the not-yet-created", got)
	}
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "starting-2") || !strings.Contains(joined, "Progressing") {
		t.Errorf("pending = %v, want the Progressing pod named", got)
	}
	if !strings.Contains(joined, "not-observed-3") || !strings.Contains(joined, "not yet created") {
		t.Errorf("pending = %v, want the not-yet-observed target named", got)
	}
}

func TestPendingLines_ExcludesHooks(t *testing.T) {
	hook := hookPod("api-b", "postsync-job", "Succeeded")
	skipped := configMap("api-b", "unused")
	skipped.SetAnnotations(map[string]string{"argocd.argoproj.io/hook": "Skip"})
	got := statusLines(pending(appHealth, []*unstructured.Unstructured{hook, skipped}, nil))
	if len(got) != 0 {
		t.Errorf("pendingLines = %v, want none (hooks are excluded from the gate)", got)
	}
}

func TestHasDegradedHook(t *testing.T) {
	degradedHook := hookPod("shop", "migrate", "Failed")
	healthyHook := hookPod("shop", "migrate-ok", "Succeeded")
	degradedPlain := podObj("api-b", "crashloop", "Failed", "")

	key := func(o *unstructured.Unstructured) kube.ResourceKey { return kube.GetResourceKey(o) }

	cases := []struct {
		name   string
		target []*unstructured.Unstructured
		live   map[kube.ResourceKey]*unstructured.Unstructured
		want   bool
	}{
		{
			name:   "degraded hook present",
			target: []*unstructured.Unstructured{degradedHook},
			live:   map[kube.ResourceKey]*unstructured.Unstructured{key(degradedHook): degradedHook},
			want:   true,
		},
		{
			name:   "succeeded hook present",
			target: []*unstructured.Unstructured{healthyHook},
			live:   map[kube.ResourceKey]*unstructured.Unstructured{key(healthyHook): healthyHook},
			want:   false,
		},
		{
			name:   "hook absent (deleted after running)",
			target: []*unstructured.Unstructured{degradedHook},
			live:   map[kube.ResourceKey]*unstructured.Unstructured{},
			want:   false,
		},
		{
			name:   "degraded non-hook is not a hook re-run trigger",
			target: []*unstructured.Unstructured{degradedPlain},
			live:   map[kube.ResourceKey]*unstructured.Unstructured{key(degradedPlain): degradedPlain},
			want:   false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := hasDegradedHook(c.target, c.live); got != c.want {
				t.Errorf("hasDegradedHook = %v, want %v", got, c.want)
			}
		})
	}
}

func TestPendingLines_EmptyWhenAllHealthy(t *testing.T) {
	a := podObj("api-b", "ready-a", "Succeeded", "")
	b := configMap("api-b", "config-b")
	lives := map[kube.ResourceKey]*unstructured.Unstructured{
		kube.GetResourceKey(a): a,
		kube.GetResourceKey(b): b,
	}
	if got := statusLines(pending(appHealth, []*unstructured.Unstructured{a, b}, lives)); len(got) != 0 {
		t.Errorf("pendingLines = %v, want none (all healthy/no-health)", got)
	}
}

type unavailableCache struct{ cache.ClusterCache }

func (unavailableCache) GetManagedLiveObjs([]*unstructured.Unstructured, func(*cache.Resource) bool) (map[kube.ResourceKey]*unstructured.Unstructured, error) {
	return nil, errors.New("unavailable")
}

func TestPendingHealthCacheErrorHoldsGate(t *testing.T) {
	e := &Engine{clusterCache: unavailableCache{}}
	if len(e.pendingHealth(appHealth, nil, nil)) == 0 {
		t.Error("a live-state read error must not signal convergence")
	}
}

func TestUnhealthyStatusAssessmentErrorHoldsGate(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment", "spec": map[string]any{"replicas": "invalid"},
	}}
	if _, err := health.GetResourceHealth(obj, resourceHealth); err == nil {
		t.Fatal("invalid replica count must cause a health assessment error")
	}
	if rs, pending := unhealthyStatus(kube.GetResourceKey(obj), obj); !pending || rs.Status != "Unknown" {
		t.Errorf("a health assessment error must hold the gate as Unknown: status=%q pending=%t", rs.Status, pending)
	}
}

func TestIgnoreHealthCheckOnlyAffectsAppHealth(t *testing.T) {
	pod := podObj("team-a", "api-b", "Failed", "")
	target := []*unstructured.Unstructured{pod.DeepCopy()}
	lives := map[kube.ResourceKey]*unstructured.Unstructured{kube.GetResourceKey(pod): pod}
	pod.SetAnnotations(map[string]string{"argocd.argoproj.io/ignore-healthcheck": "true"})
	if got := pending(appHealth, target, lives); len(got) != 0 {
		t.Errorf("final gate blocked by ignored pod: %v", got)
	}
	if got := degradedLines(lives); len(got) != 0 {
		t.Errorf("ignored pod degraded the app: %v", got)
	}
	if got := pending(unhealthyStatus, target, lives); len(got) != 1 {
		t.Errorf("wave wait omitted ignored pod: %v", got)
	}
	if got := unhealthyStatuses(lives); len(got) != 1 || got[0].Name != pod.GetName() {
		t.Errorf("wave timeout omitted ignored pod: %v", got)
	}
}

func TestPausedDeploymentWaitsUnlessIgnored(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment", "spec": map[string]any{"paused": true},
	}}
	key := kube.GetResourceKey(obj)
	if rs, wait := appHealth(key, obj); !wait || rs.Status != "Suspended" {
		t.Errorf("paused deployment: status=%q wait=%t", rs.Status, wait)
	}
	if got := degradedLines(map[kube.ResourceKey]*unstructured.Unstructured{key: obj}); len(got) != 0 {
		t.Errorf("suspension degraded the app: %v", got)
	}
	obj.SetAnnotations(map[string]string{"argocd.argoproj.io/ignore-healthcheck": "true"})
	if rs, wait := appHealth(key, obj); wait {
		t.Errorf("ignored suspension blocked the app: %+v", rs)
	}
}
