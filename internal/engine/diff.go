package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/hook"
	syncresource "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/resource"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

type DiffType int

const (
	DiffUpdate DiffType = iota
	DiffCreate
	// DiffPrune marks a tracked live resource absent from the target.
	DiffPrune
)

func (t DiffType) String() string {
	switch t {
	case DiffCreate:
		return "create"
	case DiffPrune:
		return "prune"
	default:
		return "update"
	}
}

// Before and After hold YAML with Secret values masked. An absent side is empty.
// For updates, Before is normalized live state and After is predicted live state.
type ResourceDiff struct {
	Group, Kind, Namespace, Name string
	Type                         DiffType
	Before, After                string
}

func (d ResourceDiff) key() kube.ResourceKey {
	return kube.NewResourceKey(d.Group, d.Kind, d.Namespace, d.Name)
}

type DiffOptions struct {
	// Prune includes eligible live-only resources. Match the sync's prune setting.
	Prune bool
	// Namespace defaults namespaced targets before matching them to live resources.
	Namespace string
	// ServerSide compares the API server's dry-run prediction with live state.
	// A dry-run error falls back to the client diff for that resource only.
	ServerSide bool
}

// Diff previews changes to already rendered resources without applying them or running hooks.
func (e *Engine) Diff(ctx context.Context, app string, resources []*unstructured.Unstructured, opts DiffOptions) ([]ResourceDiff, error) {
	target := StampTracking(app, resources)
	if opts.Namespace != "" {
		fillDefaultNamespace(target, opts.Namespace, e.clusterCache.IsNamespaced)
	}
	isManaged := appManaged(app)
	live, err := e.clusterCache.GetManagedLiveObjs(target, isManaged)
	if err != nil {
		return nil, fmt.Errorf("reading live state of %q: %w", app, err)
	}
	rec := sync.Reconcile(target, live, opts.Namespace, e.clusterCache)
	d, cleanup, err := e.displayDiffer(opts.ServerSide)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return diffResources(ctx, rec, opts.Prune, d)
}

// LiveObjects reads managed resources from the warm cache using the same target keys as Sync.
func (e *Engine) LiveObjects(app, namespace string, resources []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	target := StampTracking(app, resources)
	if namespace != "" {
		fillDefaultNamespace(target, namespace, e.clusterCache.IsNamespaced)
	}
	isManaged := appManaged(app)
	live, err := e.clusterCache.GetManagedLiveObjs(target, isManaged)
	if err != nil {
		return nil, fmt.Errorf("reading live state of %q: %w", app, err)
	}
	out := make([]*unstructured.Unstructured, 0, len(live))
	for _, o := range live {
		out = append(out, o)
	}
	return out, nil
}

// A deletion can have Modified=false, so classify it by the missing target instead.
func diffResources(ctx context.Context, rec sync.ReconciliationResult, prune bool, d *differ) ([]ResourceDiff, error) {
	var out []ResourceDiff
	for i := range rec.Target {
		t, l := rec.Target[i], rec.Live[i]
		if isHook(t) || isHook(l) {
			continue
		}
		if t == nil && (!prune || pruningDisabled(l)) {
			continue
		}
		dr, err := d.classify(ctx, t, l)
		if err != nil {
			return nil, fmt.Errorf("diffing resource: %w", err)
		}
		var rd ResourceDiff
		switch {
		case t != nil && l == nil:
			rd = newResourceDiff(kube.GetResourceKey(t), DiffCreate)
		case t == nil && l != nil:
			rd = newResourceDiff(kube.GetResourceKey(l), DiffPrune)
		default:
			if !dr.Modified {
				continue
			}
			rd = newResourceDiff(kube.GetResourceKey(t), DiffUpdate)
		}
		if isSecret(t) || isSecret(l) {
			if err := maskSecretDiff(dr); err != nil {
				// NestedMap can quote the Secret value in its error.
				return nil, fmt.Errorf("cannot mask Secret %s/%s", rd.Namespace, rd.Name)
			}
		}
		if rd.Before, err = jsonToYAML(dr.NormalizedLive); err != nil {
			return nil, err
		}
		if rd.After, err = jsonToYAML(dr.PredictedLive); err != nil {
			return nil, err
		}
		out = append(out, rd)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].sortKey() < out[j].sortKey() })
	return out, nil
}

// ResourceKey.String needs an addressable key because it has a pointer receiver.
func (d ResourceDiff) sortKey() string {
	k := d.key()
	return k.String()
}

func newResourceDiff(key kube.ResourceKey, typ DiffType) ResourceDiff {
	return ResourceDiff{Group: key.Group, Kind: key.Kind, Namespace: key.Namespace, Name: key.Name, Type: typ}
}

func isHook(obj *unstructured.Unstructured) bool {
	return obj != nil && hook.IsHook(obj)
}

// Server-owned fields do not represent changes to the rendered target.
var diffNoiseFields = [][]string{
	{"metadata", "managedFields"},
	{"metadata", "creationTimestamp"},
	{"metadata", "generation"},
	{"metadata", "resourceVersion"},
	{"metadata", "uid"},
	{"metadata", "selfLink"},
	{"status"},
}

func normalizeForDiff(obj *unstructured.Unstructured, stripLabel bool) *unstructured.Unstructured {
	if obj == nil {
		return nil
	}
	c := obj.DeepCopy()
	stripDiffNoise(c, stripLabel)
	return c
}

func stripDiffNoise(obj *unstructured.Unstructured, stripLabel bool) {
	for _, path := range diffNoiseFields {
		unstructured.RemoveNestedField(obj.Object, path...)
	}
	if stripLabel {
		unstructured.RemoveNestedField(obj.Object, "metadata", "labels", TrackingLabel)
		if labels, found, _ := unstructured.NestedMap(obj.Object, "metadata", "labels"); found && len(labels) == 0 {
			unstructured.RemoveNestedField(obj.Object, "metadata", "labels")
		}
	}
}

// Honor the engine's Prune=false annotation so the preview excludes skipped deletions.
func pruningDisabled(obj *unstructured.Unstructured) bool {
	return obj != nil && syncresource.HasAnnotationOption(obj, common.AnnotationSyncOptions, common.SyncOptionPrune+"="+common.SyncValueFalse)
}

func isSecret(obj *unstructured.Unstructured) bool {
	if obj == nil {
		return false
	}
	gvk := obj.GroupVersionKind()
	return gvk.Group == "" && gvk.Kind == "Secret"
}

func jsonToYAML(b []byte) (string, error) {
	if len(b) == 0 || string(b) == "null" {
		return "", nil
	}
	y, err := yaml.JSONToYAML(b)
	if err != nil {
		return "", fmt.Errorf("rendering diff as YAML: %w", err)
	}
	return string(y), nil
}

// Mask the prediction, not the input: the API server can change Secret data.
func maskSecretDiff(dr *diff.DiffResult) error {
	var predicted, live *unstructured.Unstructured
	if err := json.Unmarshal(dr.PredictedLive, &predicted); err != nil {
		return err
	}
	if err := json.Unmarshal(dr.NormalizedLive, &live); err != nil {
		return err
	}
	for _, obj := range []*unstructured.Unstructured{predicted, live} {
		if obj == nil {
			continue
		}
		// Shallow server-side creates and prunes skip the noise normalizer.
		stripDiffNoise(obj, true)
	}
	predicted, live, err := diff.HideSecretData(predicted, live, nil)
	if err != nil {
		return err
	}
	if dr.PredictedLive, err = json.Marshal(predicted); err != nil {
		return err
	}
	dr.NormalizedLive, err = json.Marshal(live)
	return err
}
