package engine

import (
	"encoding/json"
	"fmt"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type healthOverrides map[schema.GroupKind]func(*unstructured.Unstructured) *health.HealthStatus

// Sync waves and the final gate must agree on readiness.
var resourceHealth = healthOverrides{
	{Group: "autoscaling", Kind: "HorizontalPodAutoscaler"}:        hpaHealth,
	{Group: "elasticsearch.k8s.elastic.co", Kind: "Elasticsearch"}: eckElasticsearchHealth,
}

func (checks healthOverrides) GetResourceHealth(obj *unstructured.Unstructured) (*health.HealthStatus, error) {
	if fn := checks[obj.GroupVersionKind().GroupKind()]; fn != nil {
		return fn(obj), nil
	}
	return nil, nil
}

// ArgoCD's elasticsearch.k8s.elastic.co/Elasticsearch/health.lua gates on node count and color.
// Progressing and Unknown hold the wave, while Degraded fails it.
func eckElasticsearchHealth(obj *unstructured.Unstructured) *health.HealthStatus {
	unknown := &health.HealthStatus{
		Status:  health.HealthStatusUnknown,
		Message: "Elasticsearch cluster status is unknown",
	}

	availableNodes, found, err := unstructured.NestedInt64(obj.Object, "status", "availableNodes")
	if err != nil || !found {
		return unknown
	}

	var desired int64
	nodeSets, _, _ := unstructured.NestedSlice(obj.Object, "spec", "nodeSets")
	for _, ns := range nodeSets {
		m, ok := ns.(map[string]interface{})
		if !ok {
			continue
		}
		if count, ok, _ := unstructured.NestedInt64(m, "count"); ok {
			desired += count
		}
	}

	if availableNodes < desired {
		return &health.HealthStatus{
			Status:  health.HealthStatusProgressing,
			Message: fmt.Sprintf("The desired amount of availableNodes is %d but the current amount is %d", desired, availableNodes),
		}
	}
	if availableNodes != desired {
		return unknown
	}

	// The upstream check needs both phase and color before it trusts the phase.
	phase, phaseOK, _ := unstructured.NestedString(obj.Object, "status", "phase")
	colour, colourOK, _ := unstructured.NestedString(obj.Object, "status", "health")
	if !phaseOK || !colourOK {
		return unknown
	}
	switch phase {
	case "Ready":
		switch colour {
		case "green":
			return &health.HealthStatus{Status: health.HealthStatusHealthy, Message: "Elasticsearch Cluster status is Green"}
		case "yellow":
			return &health.HealthStatus{Status: health.HealthStatusProgressing, Message: "Elasticsearch Cluster status is Yellow. Check the status of indices, replicas and shards"}
		case "red":
			return &health.HealthStatus{Status: health.HealthStatusDegraded, Message: "Elasticsearch Cluster status is Red. Check the status of indices, replicas and shards"}
		}
	case "ApplyingChanges":
		return &health.HealthStatus{Status: health.HealthStatusProgressing, Message: "Elasticsearch phase is ApplyingChanges"}
	case "MigratingData":
		return &health.HealthStatus{Status: health.HealthStatusProgressing, Message: "Elasticsearch phase is MigratingData"}
	case "Invalid":
		return &health.HealthStatus{Status: health.HealthStatusDegraded, Message: "Elasticsearch phase is Invalid"}
	}
	return unknown
}

// Local clusters often lack metrics. The engine then reports a working HPA as Degraded.
func hpaHealth(obj *unstructured.Unstructured) *health.HealthStatus {
	var conditions []any
	switch obj.GetAPIVersion() {
	case "autoscaling/v1":
		raw := obj.GetAnnotations()["autoscaling.alpha.kubernetes.io/conditions"]
		if json.Unmarshal([]byte(raw), &conditions) != nil {
			return nil
		}
	case "autoscaling/v2":
		conditions, _, _ = unstructured.NestedSlice(obj.Object, "status", "conditions")
	}
	for _, condition := range conditions {
		c, _ := condition.(map[string]any)
		if c["type"] == "AbleToScale" && c["status"] == "True" {
			return &health.HealthStatus{Status: health.HealthStatusHealthy}
		}
	}
	return nil
}
