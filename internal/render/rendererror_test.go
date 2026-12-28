package render

import (
	"errors"
	"strings"
	"testing"
)

func TestCleanRenderError_MissingCRD(t *testing.T) {
	raw := errors.New(`Error: unable to build kubernetes objects from release manifest: resource mapping not found for name: "shop-widget" namespace: "shop" from "": no matches for kind "Widget" in version "example.com/v1alpha1"
ensure CRDs are installed first: unable to run: '/tmp/ksync-helm-123/helm template shop /repo/charts/local-shop --namespace shop -f /tmp/kustomize-helm-456/local-shop-kustomize-values.yaml --include-crds' with env=[HELM_CONFIG_HOME=/tmp/kustomize-helm-456/helm HELM_CACHE_HOME=/tmp/kustomize-helm-456/helm/.cache HELM_DATA_HOME=/tmp/kustomize-helm-456/helm/.data] (is '/tmp/ksync-helm-123/helm' installed?): exit status 1`)

	if msg := cleanRenderError(raw, false).Error(); !strings.Contains(msg, "no matches for kind") || strings.Contains(msg, "helmLookup") {
		t.Errorf("unexpected advice without lookup: %s", msg)
	}
	got := cleanRenderError(raw, true)
	msg := got.Error()

	for _, want := range []string{"Widget", "example.com/v1alpha1", "Remove `helmLookup: true`"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q:\n%s", want, msg)
		}
	}
	if !strings.Contains(strings.ToLower(msg), "install") {
		t.Errorf("message should point at installing the CRD:\n%s", msg)
	}
	for _, noise := range []string{"unable to run", "env=[", "installed?", "exit status", "/tmp/ksync-helm", "kustomize-helm"} {
		if strings.Contains(msg, noise) {
			t.Errorf("message still carries kustomize noise %q:\n%s", noise, msg)
		}
	}
	if !errors.Is(got, raw) {
		t.Errorf("raw error must stay reachable via Unwrap for -v / errors.Is")
	}
}

func TestCleanRenderError_NonCRDHelmFailure(t *testing.T) {
	raw := errors.New(`Error: template: local-shop/templates/deploy.yaml:10:5: executing "local-shop/templates/deploy.yaml" at <.Values.missing>: nil pointer evaluating interface {}.field: unable to run: '/tmp/ksync-helm-123/helm template shop /repo/charts/local-shop --include-crds' with env=[HELM_CONFIG_HOME=/tmp/x HELM_CACHE_HOME=/tmp/x/.cache HELM_DATA_HOME=/tmp/x/.data] (is '/tmp/ksync-helm-123/helm' installed?): exit status 1`)

	msg := cleanRenderError(raw, false).Error()

	if !strings.Contains(msg, "nil pointer evaluating") {
		t.Errorf("helm's own template error must survive:\n%s", msg)
	}
	for _, noise := range []string{"unable to run", "env=[", "installed?", "exit status"} {
		if strings.Contains(msg, noise) {
			t.Errorf("kustomize noise %q not stripped:\n%s", noise, msg)
		}
	}
	if strings.TrimSpace(msg) == "" {
		t.Fatal("cleaned message must never be empty")
	}
}

func TestCleanRenderError_PassthroughUnrelated(t *testing.T) {
	raw := errors.New("accumulating resources: open kustomization.yaml: no such file or directory")
	if got := cleanRenderError(raw, false); got != raw {
		t.Errorf("unrelated error must be returned unchanged; got %v", got)
	}
}

func TestCleanRenderError_EmptyStderrKeepsRaw(t *testing.T) {
	raw := errors.New(`   : unable to run: '/tmp/ksync-helm-123/helm template shop /repo/charts/local-shop' with env=[HELM_CONFIG_HOME=/tmp/x] (is '/tmp/ksync-helm-123/helm' installed?): exit status 1`)
	if got := cleanRenderError(raw, false); got != raw {
		t.Errorf("empty helm stderr must keep the raw error; got %v", got)
	}
}
