package watch

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/motoki317/ksync/internal/render"
)

func TestDependencyRoots_ChartHomeOutsideRoot(t *testing.T) {
	tmp := t.TempDir()
	write(t, tmp, "app/kustomization.yaml", `
helmGlobals:
  chartHome: ../charts
helmCharts:
  - name: service
    releaseName: api-b
`)
	got, err := DependencyRoots(filepath.Join(tmp, "app"))
	if err != nil {
		t.Fatalf("DependencyRoots: %v", err)
	}
	if want := []string{filepath.Join(tmp, "charts")}; !reflect.DeepEqual(got, want) {
		t.Errorf("DependencyRoots = %v, want %v", got, want)
	}
}

func TestDependencyRoots_ChartHomeInsideRootIsNotADependency(t *testing.T) {
	tmp := t.TempDir()
	write(t, tmp, "app/kustomization.yaml", `
helmCharts:
  - name: service
    releaseName: api-b
`)
	got, err := DependencyRoots(filepath.Join(tmp, "app"))
	if err != nil {
		t.Fatalf("DependencyRoots: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("DependencyRoots = %v, want none (default chartHome lives inside the app dir)", got)
	}
}

func TestDependencyRoots_PlainKustomizationHasNone(t *testing.T) {
	tmp := t.TempDir()
	write(t, tmp, "app/kustomization.yaml", "resources:\n  - configmap.yaml\n")
	got, err := DependencyRoots(filepath.Join(tmp, "app"))
	if err != nil {
		t.Fatalf("DependencyRoots: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("DependencyRoots = %v, want none", got)
	}
}

func TestDependencyRoots_ResourceRefsEscapingRootAreFollowedTransitively(t *testing.T) {
	tmp := t.TempDir()
	write(t, tmp, "app/kustomization.yaml", "resources:\n  - ../base\n")
	write(t, tmp, "base/kustomization.yaml", "resources:\n  - ../common/thing.yaml\n")
	write(t, tmp, "common/thing.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: thing\n")
	got, err := DependencyRoots(filepath.Join(tmp, "app"))
	if err != nil {
		t.Fatalf("DependencyRoots: %v", err)
	}
	want := []string{filepath.Join(tmp, "base"), filepath.Join(tmp, "common", "thing.yaml")}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DependencyRoots = %v, want %v", got, want)
	}
}

func TestDependencyRoots_NestedKustomizationInsideRootCanEscape(t *testing.T) {
	tmp := t.TempDir()
	write(t, tmp, "app/kustomization.yaml", "resources:\n  - sub\n")
	write(t, tmp, "app/sub/kustomization.yaml", `
helmGlobals:
  chartHome: ../../charts
helmCharts:
  - name: service
    releaseName: api-b
`)
	got, err := DependencyRoots(filepath.Join(tmp, "app"))
	if err != nil {
		t.Fatalf("DependencyRoots: %v", err)
	}
	if want := []string{filepath.Join(tmp, "charts")}; !reflect.DeepEqual(got, want) {
		t.Errorf("nested kustomization must contribute the outside chart directory, not the inside directory: got %v, want %v", got, want)
	}
}

func TestDependencyRoots_RemoteRefsAreIgnored(t *testing.T) {
	tmp := t.TempDir()
	write(t, tmp, "app/kustomization.yaml", `
resources:
  - github.com/org/repo//manifests?ref=v1.0.0
  - https://example.com/manifest.yaml
patches:
  - path: https://example.com/patch.yaml
`)
	got, err := DependencyRoots(filepath.Join(tmp, "app"))
	if err != nil {
		t.Fatalf("DependencyRoots: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("DependencyRoots = %v, want none (remote refs are not watchable)", got)
	}
}

func TestDependencyRoots_CyclicReferencesTerminate(t *testing.T) {
	tmp := t.TempDir()
	write(t, tmp, "a/kustomization.yaml", "resources:\n  - ../b\n")
	write(t, tmp, "b/kustomization.yaml", "resources:\n  - ../a\n")
	got, err := DependencyRoots(filepath.Join(tmp, "a"))
	if err != nil {
		t.Fatalf("DependencyRoots: %v", err)
	}
	if want := []string{filepath.Join(tmp, "b")}; !reflect.DeepEqual(got, want) {
		t.Errorf("DependencyRoots = %v, want %v", got, want)
	}
}

func TestDependencyRoots_HelmValuesFilesOutsideRoot(t *testing.T) {
	tmp := t.TempDir()
	write(t, tmp, "app/kustomization.yaml", `
helmCharts:
  - name: service
    releaseName: api-b
    valuesFile: ../values/api-b.yaml
    additionalValuesFiles:
      - ../values/common.yaml
`)
	got, err := DependencyRoots(filepath.Join(tmp, "app"))
	if err != nil {
		t.Fatalf("DependencyRoots: %v", err)
	}
	want := []string{
		filepath.Join(tmp, "values", "api-b.yaml"),
		filepath.Join(tmp, "values", "common.yaml"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DependencyRoots = %v, want %v", got, want)
	}
}

func TestDependencyRoots_MissingOutsideResourceIsStillARoot(t *testing.T) {
	tmp := t.TempDir()
	write(t, tmp, "app/kustomization.yaml", "resources: [../absent.yaml]\n")
	got, err := DependencyRoots(filepath.Join(tmp, "app"))
	if err != nil || !reflect.DeepEqual(got, []string{filepath.Join(tmp, "absent.yaml")}) {
		t.Fatalf("missing outside resource must remain a watch root: got %v, %v", got, err)
	}
}

func TestDependencyRoots_MissingKustomizationIsAnError(t *testing.T) {
	tmp := t.TempDir()
	if _, err := DependencyRoots(filepath.Join(tmp, "app")); err == nil {
		t.Fatal("DependencyRoots succeeded on a directory without a kustomization file")
	}
}

func write(t *testing.T, base, rel, content string) {
	t.Helper()
	path := filepath.Join(base, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestExternalPatchAtomicSave(t *testing.T) {
	tmp := t.TempDir()
	app := filepath.Join(tmp, "shop")
	patch := filepath.Join(tmp, "shared", "patch.yaml")
	write(t, app, "kustomization.yaml", "resources: [base]\n")
	write(t, app, "base/kustomization.yaml", "resources: [config.yaml]\npatches:\n- path: ../../shared/patch.yaml\n")
	manifest := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: shop\n"
	write(t, app, "base/config.yaml", manifest)
	patchWith := func(value string) string { return manifest + "  labels:\n    revision: " + value + "\n" }
	write(t, tmp, "shared/patch.yaml", patchWith("first"))
	checkRender := func(want string) {
		t.Helper()
		result, err := render.New(render.Options{}).Render(app, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := result.Objects[0].GetLabels()["revision"]; got != want {
			t.Fatalf("rendered revision = %q, want %q", got, want)
		}
	}
	checkRender("first")
	deps, err := DependencyRoots(app)
	if err != nil {
		t.Fatal(err)
	}
	roots := append([]string{app}, deps...)
	mapping := NewMapping([]AppRoots{{App: "shop", Roots: roots}, {App: "api-b", Roots: []string{filepath.Join(tmp, "api-b")}}})
	if got := mapping.AffectedBy(patch); !reflect.DeepEqual(got, []string{"shop"}) {
		t.Fatalf("patch owners = %v, want [shop]", got)
	}
	if got := mapping.AffectedBy(filepath.Join(tmp, "shared", "other.yaml")); len(got) != 0 {
		t.Fatalf("sibling owners = %v, want none", got)
	}
	w := newTestWatcher(t, roots...)
	for _, value := range []string{"second", "third"} {
		write(t, tmp, "replacement", patchWith(value))
		if err := os.Rename(filepath.Join(tmp, "replacement"), patch); err != nil {
			t.Fatal(err)
		}
		expectEvent(t, w, patch)
		checkRender(value)
	}
}
