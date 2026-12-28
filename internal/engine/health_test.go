package engine

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func eckES(nodeCounts []int64, status map[string]interface{}) *unstructured.Unstructured {
	nodeSets := make([]interface{}, len(nodeCounts))
	for i, c := range nodeCounts {
		nodeSets[i] = map[string]interface{}{"count": c}
	}
	obj := map[string]interface{}{
		"apiVersion": "elasticsearch.k8s.elastic.co/v1",
		"kind":       "Elasticsearch",
		"metadata":   map[string]interface{}{"name": "es", "namespace": "ns"},
		"spec":       map[string]interface{}{"nodeSets": nodeSets},
	}
	if status != nil {
		obj["status"] = status
	}
	return &unstructured.Unstructured{Object: obj}
}

func TestEckElasticsearchHealth(t *testing.T) {
	cases := []struct {
		name string
		obj  *unstructured.Unstructured
		want health.HealthStatusCode
	}{
		{"no status yet", eckES([]int64{3}, nil), health.HealthStatusUnknown},
		{"availableNodes absent", eckES([]int64{3}, map[string]interface{}{"phase": "Ready"}), health.HealthStatusUnknown},
		{"fewer nodes than desired", eckES([]int64{2, 1}, map[string]interface{}{"availableNodes": int64(1)}), health.HealthStatusProgressing},
		{"ready green", eckES([]int64{3}, map[string]interface{}{"availableNodes": int64(3), "phase": "Ready", "health": "green"}), health.HealthStatusHealthy},
		{"ready yellow", eckES([]int64{3}, map[string]interface{}{"availableNodes": int64(3), "phase": "Ready", "health": "yellow"}), health.HealthStatusProgressing},
		{"ready red", eckES([]int64{3}, map[string]interface{}{"availableNodes": int64(3), "phase": "Ready", "health": "red"}), health.HealthStatusDegraded},
		{"applying changes", eckES([]int64{3}, map[string]interface{}{"availableNodes": int64(3), "phase": "ApplyingChanges", "health": "green"}), health.HealthStatusProgressing},
		{"migrating data", eckES([]int64{3}, map[string]interface{}{"availableNodes": int64(3), "phase": "MigratingData", "health": "green"}), health.HealthStatusProgressing},
		{"invalid", eckES([]int64{3}, map[string]interface{}{"availableNodes": int64(3), "phase": "Invalid", "health": "green"}), health.HealthStatusDegraded},
		{"ready no colour", eckES([]int64{3}, map[string]interface{}{"availableNodes": int64(3), "phase": "Ready"}), health.HealthStatusUnknown},
		// After scale-down the operator can report more available nodes than desired.
		{"more nodes than desired", eckES([]int64{1}, map[string]interface{}{"availableNodes": int64(2), "phase": "Ready", "health": "green"}), health.HealthStatusUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := eckElasticsearchHealth(tc.obj)
			if got == nil {
				t.Fatalf("got nil health status, want %s", tc.want)
			}
			if got.Status != tc.want {
				t.Errorf("status = %s, want %s (message: %q)", got.Status, tc.want, got.Message)
			}
		})
	}
}

func TestEckElasticsearchHealthGatesUntilGreen(t *testing.T) {
	green := eckES([]int64{3}, map[string]interface{}{"availableNodes": int64(3), "phase": "Ready", "health": "green"})
	if eckElasticsearchHealth(green).Status != health.HealthStatusHealthy {
		t.Fatal("green cluster must be Healthy")
	}
	notReady := eckES([]int64{3}, map[string]interface{}{"availableNodes": int64(1)})
	if eckElasticsearchHealth(notReady).Status == health.HealthStatusHealthy {
		t.Fatal("a still-converging cluster must not read Healthy — the wave would not wait")
	}
}

func TestResourceHealthFallsThroughForUnknownKind(t *testing.T) {
	cm := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "c", "namespace": "ns"},
	}}
	h, err := resourceHealth.GetResourceHealth(cm)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h != nil {
		t.Fatalf("want nil health (fall through to built-in), got %v", h)
	}
}

func TestHPAHealthOverride(t *testing.T) {
	healthy := &health.HealthStatus{Status: health.HealthStatusHealthy}
	for _, tc := range []struct {
		name, version, able string
		want                *health.HealthStatus
	}{
		{"healthy without metrics", "v2", "True", healthy},
		{"healthy without metrics in v1", "v1", "True", healthy},
		{"not able to scale", "v2", "False", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "autoscaling/" + tc.version, "kind": "HorizontalPodAutoscaler"}}
			conditions := []any{
				map[string]any{"type": "AbleToScale", "status": tc.able},
				map[string]any{"type": "ScalingActive", "status": "False", "reason": "InvalidSelector"},
			}
			if tc.version == "v1" {
				data, err := json.Marshal(conditions)
				if err != nil {
					t.Fatal(err)
				}
				obj.SetAnnotations(map[string]string{"autoscaling.alpha.kubernetes.io/conditions": string(data)})
			} else {
				obj.Object["status"] = map[string]any{"conditions": conditions}
			}
			got, err := resourceHealth.GetResourceHealth(obj)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
