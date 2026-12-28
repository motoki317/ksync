package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync"
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func cmWithData(ns, name string, data map[string]string) *unstructured.Unstructured {
	d := make(map[string]any, len(data))
	for k, v := range data {
		d[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"data":       d,
	}}
}

func secretWithData(ns, name string, data map[string]string) *unstructured.Unstructured {
	d := make(map[string]any, len(data))
	for k, v := range data {
		d[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"data":       d,
	}}
}

func reconciled(pairs ...[2]*unstructured.Unstructured) sync.ReconciliationResult {
	var r sync.ReconciliationResult
	for _, p := range pairs {
		r.Target = append(r.Target, p[0])
		r.Live = append(r.Live, p[1])
	}
	return r
}

func pair(target, live *unstructured.Unstructured) [2]*unstructured.Unstructured {
	return [2]*unstructured.Unstructured{target, live}
}

func clientDiffer() *differ {
	return &differ{stripLabel: true, log: logr.Discard()}
}

func TestDiffResources_ClassifiesByReconciledPair(t *testing.T) {
	create := pair(configMap("team-a", "new-cm"), nil)
	update := pair(cmWithData("team-a", "settings", map[string]string{"k": "v2"}),
		cmWithData("team-a", "settings", map[string]string{"k": "v1"}))
	unchanged := pair(cmWithData("team-a", "stable", map[string]string{"k": "same"}),
		cmWithData("team-a", "stable", map[string]string{"k": "same"}))
	prune := pair(nil, configMap("team-a", "old-cm"))

	got, err := diffResources(t.Context(), reconciled(create, update, unchanged, prune), true, clientDiffer())
	if err != nil {
		t.Fatalf("diffResources: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d diffs, want 3 (create, update, prune; unchanged excluded): %+v", len(got), got)
	}
	byName := map[string]ResourceDiff{}
	for _, d := range got {
		byName[d.Name] = d
	}
	if d := byName["new-cm"]; d.Type != DiffCreate || d.Before != "" || !strings.Contains(d.After, "new-cm") {
		t.Errorf("new-cm = %+v, want create with empty Before and a populated After", d)
	}
	if d := byName["settings"]; d.Type != DiffUpdate || !strings.Contains(d.Before, "v1") || !strings.Contains(d.After, "v2") {
		t.Errorf("settings = %+v, want update from v1 to v2", d)
	}
	if d := byName["old-cm"]; d.Type != DiffPrune || d.After != "" || !strings.Contains(d.Before, "old-cm") {
		t.Errorf("old-cm = %+v, want prune with a populated Before and empty After", d)
	}
	if _, ok := byName["stable"]; ok {
		t.Errorf("unchanged resource must not appear in the diff: %+v", byName["stable"])
	}
}

func TestDiffResources_PruneDisabledHidesPruneCandidates(t *testing.T) {
	got, err := diffResources(t.Context(), reconciled(pair(nil, configMap("team-a", "old-cm"))), false, clientDiffer())
	if err != nil {
		t.Fatalf("diffResources: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want none (prune disabled)", got)
	}
}

func TestDiffResources_RespectsPruneFalseOption(t *testing.T) {
	keep := configMap("team-a", "keep-me")
	keep.SetAnnotations(map[string]string{"argocd.argoproj.io/sync-options": "Prune=false"})
	got, err := diffResources(t.Context(), reconciled(pair(nil, keep)), true, clientDiffer())
	if err != nil {
		t.Fatalf("diffResources: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want none (Prune=false opts the resource out of pruning)", got)
	}
}

func TestDiffResources_LiveHook(t *testing.T) {
	live := hookPod(contractNamespace, contractName, "Succeeded")
	extra := hookPod(contractNamespace, "extra", "Succeeded")
	rec := reconciled(pair(contractPod(), live), pair(nil, extra))
	got, err := diffResources(t.Context(), rec, true, clientDiffer())
	if err != nil || len(got) != 1 || got[0].Type != DiffUpdate || got[0].Name != contractName {
		t.Errorf("want an update for the ordinary target and no hook prune, got %+v, %v", got, err)
	}
}

func TestDiffResources_StripsApplyNoise(t *testing.T) {
	target := cmWithData("team-a", "settings", map[string]string{"k": "v"})
	live := cmWithData("team-a", "settings", map[string]string{"k": "v"})
	live.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "kubectl", Operation: "Apply"}})
	live.SetResourceVersion("12345")
	live.SetLabels(map[string]string{TrackingLabel: "settings"})
	if err := unstructured.SetNestedMap(live.Object, map[string]any{"phase": "Active"}, "status"); err != nil {
		t.Fatalf("set status: %v", err)
	}

	got, err := diffResources(t.Context(), reconciled(pair(target, live)), true, clientDiffer())
	if err != nil {
		t.Fatalf("diffResources: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want none (only apply-noise fields differ)", got)
	}
}

func TestDiffResources_MasksSecretValues(t *testing.T) {
	secret := secretWithData("team-a", "creds", map[string]string{"password": "c3VwZXItc2VjcmV0"})
	got, err := diffResources(t.Context(), reconciled(pair(secret, nil)), true, clientDiffer())
	if err != nil {
		t.Fatalf("diffResources: %v", err)
	}
	if len(got) != 1 || got[0].Type != DiffCreate {
		t.Fatalf("got %+v, want one create", got)
	}
	if strings.Contains(got[0].After, "c3VwZXItc2VjcmV0") {
		t.Errorf("secret value leaked into the diff: %s", got[0].After)
	}
	if !strings.Contains(got[0].After, "++++++++") {
		t.Errorf("secret value not masked; After = %s", got[0].After)
	}
}

func TestDiffResources_SecretValueOnlyChangeIsUpdate(t *testing.T) {
	before := secretWithData("team-a", "creds", map[string]string{"password": "b2xk"})
	after := secretWithData("team-a", "creds", map[string]string{"password": "bmV3LXZhbHVl"})
	got, err := diffResources(t.Context(), reconciled(pair(after, before)), true, clientDiffer())
	if err != nil {
		t.Fatalf("diffResources: %v", err)
	}
	if len(got) != 1 || got[0].Type != DiffUpdate {
		t.Fatalf("got %+v, want one update (value changed)", got)
	}
	checkMaskedUpdate(t, got[0])
}

func checkMaskedUpdate(t *testing.T, got ResourceDiff) {
	t.Helper()
	for _, v := range []string{"b2xk", "bmV3LXZhbHVl"} {
		if strings.Contains(got.Before, v) || strings.Contains(got.After, v) {
			t.Errorf("secret value %q leaked into the diff: before=%q after=%q", v, got.Before, got.After)
		}
	}
	if got.Before == got.After {
		t.Errorf("masked sides are identical, so the value change would not render: %q", got.Before)
	}
	if !strings.Contains(got.Before, "++++++++") || !strings.Contains(got.After, "++++++++") {
		t.Errorf("expected masked values on both sides: before=%q after=%q", got.Before, got.After)
	}
}

type prediction struct{ *unstructured.Unstructured }

func (p prediction) Run(context.Context, *unstructured.Unstructured, string) (string, error) {
	b, err := p.MarshalJSON()
	return string(b), err
}

func TestDiffResources_ServerSideSecretUpdate(t *testing.T) {
	live := secretWithData("team-a", "creds", map[string]string{"password": "b2xk"})
	predicted := secretWithData("team-a", "creds", map[string]string{"password": "bmV3LXZhbHVl"})
	d := &differ{serverOpts: []diff.Option{
		diff.WithServerSideDiff(true),
		diff.WithIgnoreMutationWebhook(false),
		diff.WithServerSideDryRunner(prediction{predicted}),
	}}
	// Only the dry-run prediction changes, so a client-side fallback cannot pass.
	got, err := diffResources(t.Context(), reconciled(pair(live.DeepCopy(), live)), true, d)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Type != DiffUpdate {
		t.Fatalf("got %+v, want one server-side update", got)
	}
	checkMaskedUpdate(t, got[0])
}

func TestDiffResources_ServerSideSecretPrune(t *testing.T) {
	live := secretWithData("team-a", "creds", map[string]string{"password": "b2xk"})
	live.SetLabels(map[string]string{TrackingLabel: "shop"})
	d := &differ{stripLabel: true, serverOpts: []diff.Option{diff.WithServerSideDiff(true)}}
	got, err := diffResources(t.Context(), reconciled(pair(nil, live)), true, d)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Type != DiffPrune || got[0].After != "" ||
		!strings.Contains(got[0].Before, "++++++++") || strings.Contains(got[0].Before, "b2xk") || strings.Contains(got[0].Before, TrackingLabel) {
		t.Fatalf("want a masked deletion without the tracking label, got %+v", got)
	}
}

func TestIgnoreDifferences(t *testing.T) {
	target := contractPod()
	target.SetAnnotations(map[string]string{"argocd.argoproj.io/ignore-differences": "jsonPointers: [/missing, /spec/containers/0/image, /metadata/labels/team~1size]"})
	live := target.DeepCopy()
	live.SetLabels(map[string]string{TrackingLabel: "shop", "team/size": "large"})
	live.Object["spec"] = map[string]any{"containers": []any{map[string]any{"name": "app", "image": "example.com/shop:old"}}}
	live.Object["status"] = map[string]any{"phase": "Succeeded"}
	e := podEngine(t, live.DeepCopy)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if results, err := e.sync(ctx, "shop", []*unstructured.Unstructured{target}, SyncOptions{Namespace: contractNamespace, FailFast: true}); err != nil || len(results) != 0 {
		t.Errorf("applied ignored drift: %v, %v", results, err)
	}
	server := &differ{stripLabel: true, serverOpts: []diff.Option{
		diff.WithServerSideDiff(true),
		diff.WithIgnoreMutationWebhook(false),
		diff.WithServerSideDryRunner(prediction{target}),
	}}
	for _, d := range []*differ{clientDiffer(), server} {
		target.SetLabels(map[string]string{"team/size": "small"})
		rec := reconciled(pair(target, live))
		if got, err := diffResources(t.Context(), rec, true, d); err != nil || len(got) != 0 {
			t.Errorf("server=%t: ignored drift: %v, %v", len(d.serverOpts) > 0, got, err)
		}
		target.SetLabels(map[string]string{"extra": "yes"})
		if got, err := diffResources(t.Context(), rec, true, d); err != nil || len(got) != 1 || strings.Contains(got[0].After, "image:") {
			t.Errorf("server=%t: unrelated edit: %v, %v", len(d.serverOpts) > 0, got, err)
		}
	}
	if b, _ := target.MarshalJSON(); !strings.Contains(string(b), "shop:dev") {
		t.Error("ignored field removed from apply target")
	}
}
