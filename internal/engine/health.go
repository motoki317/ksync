package engine

import (
	"fmt"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Use the same custom health checks for sync waves and the final gate.
// A nil override result leaves the engine's built-in checks in effect.
var resourceHealth health.HealthOverride = customResourceHealth{}

type crHealthFunc func(*unstructured.Unstructured) *health.HealthStatus

// Port ArgoCD's resource_customizations health.lua checks so waves wait for the same resources.
var crHealthChecks = map[schema.GroupKind]crHealthFunc{
	{Group: "elasticsearch.k8s.elastic.co", Kind: "Elasticsearch"}: eckElasticsearchHealth,
}

type customResourceHealth struct{}

func (customResourceHealth) GetResourceHealth(obj *unstructured.Unstructured) (*health.HealthStatus, error) {
	if fn := crHealthChecks[obj.GroupVersionKind().GroupKind()]; fn != nil {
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
