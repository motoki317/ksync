package engine

import (
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestClassify_TrackingLabelByContext(t *testing.T) {
	target := configMap("team-a", "cm")
	target.SetLabels(map[string]string{TrackingLabel: "shop"})
	live := configMap("team-a", "cm")

	e := &Engine{log: logr.Discard()}
	apply, cleanup, err := e.applyDiffer(false)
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

	display, cleanup, err := e.displayDiffer(false)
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

	drl, err := clientDiffer().diffArray(t.Context(), configs, lives)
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
