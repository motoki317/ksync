package engine

import (
	"io/fs"
	"path"
	"reflect"
	"strings"
	"testing"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	customizations "github.com/argoproj/argo-cd/v3/resource_customizations"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestArgoCDHealth(t *testing.T) {
	read := func(t *testing.T, name string, dst any) {
		t.Helper()
		data, err := customizations.Embedded.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(data, dst); err != nil {
			t.Fatal(err)
		}
	}
	files, err := fs.Glob(customizations.Embedded, "*/*/health_test.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("finding Argo CD health tests: %v", err)
	}
	for _, file := range files {
		var suite struct {
			Tests []struct {
				InputPath    string
				HealthStatus *health.HealthStatus
			}
		}
		read(t, file, &suite)
		for _, tc := range suite.Tests {
			name := path.Join(path.Dir(file), tc.InputPath)
			t.Run(name, func(t *testing.T) {
				obj := &unstructured.Unstructured{}
				read(t, name, obj)
				got, err := resourceHealth.GetResourceHealth(obj)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, tc.HealthStatus) {
					t.Errorf("got %+v, want %+v", got, tc.HealthStatus)
				}
			})
		}
	}
}

func TestResourceHealthFallsThroughWithoutScript(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "autoscaling/v2", "kind": "HorizontalPodAutoscaler",
		"status": map[string]any{"conditions": []any{map[string]any{"type": "AbleToScale", "status": "True"}}},
	}}
	if h, err := resourceHealth.GetResourceHealth(obj); err != nil || h != nil {
		t.Fatalf("want no override, got %v, %v", h, err)
	}
}

func TestEmptyHealthTable(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "spot.io/v1", "kind": "SpotDeployment"}}
	h, err := resourceHealth.GetResourceHealth(obj)
	if err != nil || h == nil || *h != (health.HealthStatus{}) {
		t.Errorf("empty Lua result: got %+v, %v", h, err)
	}
	if rs, wait := unhealthyStatus(kube.GetResourceKey(obj), obj); wait {
		t.Errorf("empty health blocked the app: %+v", rs)
	}
}

func TestHealthErrorOmitsLuaStack(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition"}}
	_, err := resourceHealth.GetResourceHealth(obj)
	if err == nil || strings.Contains(err.Error(), "stack traceback") {
		t.Errorf("want Lua error without stack, got %v", err)
	}
}
