package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff/testdata"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
)

func TestClassify_TrackingLabelByContext(t *testing.T) {
	target := configMap("team-a", "cm")
	target.SetLabels(map[string]string{TrackingLabel: "shop"})
	live := configMap("team-a", "cm")

	e := &Engine{log: logr.Discard()}
	apply, cleanup, err := e.newDiffer(false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	dr, err := apply.classify(t.Context(), target, live)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if !dr.Modified {
		t.Error("sync must see an unlabeled live as modified, so the resource is applied and adopted")
	}

	display, cleanup, err := e.newDiffer(false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	dr, err = display.classify(t.Context(), target, live)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if dr.Modified {
		t.Error("diff display should hide a label-only adoption as noise")
	}
	normalized := target.DeepCopy()
	stripDiffNoise(normalized, display.stripLabel)
	if _, found, err := unstructured.NestedMap(normalized.Object, "metadata", "labels"); found || err != nil {
		t.Errorf("removing the only tracking label must not leave an empty labels field: found=%v err=%v", found, err)
	}
}

func TestDiffArray_AlignsAndAggregates(t *testing.T) {
	configs := []*unstructured.Unstructured{
		cmWithData("team-a", "a", map[string]string{"k": "v2"}),
		cmWithData("team-a", "b", map[string]string{"k": "same"}),
	}
	lives := []*unstructured.Unstructured{
		cmWithData("team-a", "a", map[string]string{"k": "v1"}),
		cmWithData("team-a", "b", map[string]string{"k": "same"}),
	}

	drl, _, err := clientDiffer().diffArray(t.Context(), configs, lives)
	if err != nil {
		t.Fatalf("diffArray: %v", err)
	}
	if len(drl.Diffs) != 2 {
		t.Fatalf("got %d diffs, want 2 (one per pair, in order)", len(drl.Diffs))
	}
	if !drl.Diffs[0].Modified {
		t.Error("pair 0 (v1→v2) should be modified")
	}
	if drl.Diffs[1].Modified {
		t.Error("pair 1 (unchanged) should not be modified")
	}
	if !drl.Modified {
		t.Error("list Modified should be true when any pair is modified")
	}
}

type rejected struct{ calls int }

func (r *rejected) Run(context.Context, *unstructured.Unstructured, string) (string, error) {
	r.calls++
	return "", errors.New("error when applying patch:\nsensitive\nfor: admission denied")
}

func TestComparisonReportsAllRejections(t *testing.T) {
	first := contractPod()
	second := contractPod()
	second.SetName("api-b")
	rec := reconciled(pair(first, hookPod(contractNamespace, contractName, "Succeeded")), pair(second, second.DeepCopy()), pair(configMap(contractNamespace, "new"), nil))
	r := &rejected{}
	d := &differ{serverOpts: []diff.Option{diff.WithServerSideDiff(true), diff.WithServerSideDryRunner(r)}}
	_, _, syncErr := d.diffArray(t.Context(), rec.Target, rec.Live)
	_, displayErr := diffResources(t.Context(), rec, true, d)
	for _, err := range []error{syncErr, displayErr} {
		if err == nil || !strings.Contains(err.Error(), contractName) || !strings.Contains(err.Error(), "api-b") || strings.Count(err.Error(), "admission denied") != 2 || strings.Contains(err.Error(), "sensitive") {
			t.Errorf("want both rejected pods without patch contents, got %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := d.diffArray(ctx, rec.Target, rec.Live); !errors.Is(err, context.Canceled) {
		t.Errorf("comparison after cancellation: %v", err)
	}
	if r.calls != 4 {
		t.Errorf("want dry runs only for both existing objects in each comparison, got %d", r.calls)
	}
}

func TestNamespaceWebhookDiff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(testdata.OpenAPIV2Doc)
	}))
	defer srv.Close()
	_, parser, err := (&kube.KubectlCmd{}).LoadOpenAPISchema(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	target := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "team-a"},
	}}
	predicted := target.DeepCopy()
	predicted.SetLabels(map[string]string{"injected": "yes"})
	d := &differ{serverOpts: []diff.Option{
		diff.WithServerSideDiff(true), diff.WithServerSideDryRunner(prediction{predicted}),
		diff.WithManager(fieldManager), diff.WithGVKParser(parser),
	}}
	check := func(name string, live *unstructured.Unstructured, wantModified bool) {
		t.Helper()
		got, err := d.classify(t.Context(), target, live)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Modified != wantModified {
			t.Errorf("%s: modified=%t, prediction: %s", name, got.Modified, got.PredictedLive)
		}
	}
	check("name only", target.DeepCopy(), true)

	target.SetLabels(map[string]string{"owner": "shop"})
	predicted.SetLabels(map[string]string{"owner": "shop", "injected": "yes"})
	predicted.SetManagedFields([]metav1.ManagedFieldsEntry{{
		Manager: fieldManager, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "v1", FieldsType: "FieldsV1",
		FieldsV1: metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:owner":{}}}}`),
	}})
	check("webhook only", target.DeepCopy(), false)
	live := target.DeepCopy()
	live.SetLabels(map[string]string{"owner": "api-b"})
	check("owned label changed", live, true)
}
