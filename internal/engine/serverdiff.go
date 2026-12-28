package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// A server dry-run accounts for API server defaults and field pruning that can look like drift.
type differ struct {
	serverOpts []diff.Option
	stripLabel bool
	log        logr.Logger
}

func (d *differ) classify(ctx context.Context, config, live *unstructured.Unstructured) (*diff.DiffResult, error) {
	n := noiseNormalizer{stripLabel: d.stripLabel, stripNoise: d.stripLabel || len(d.serverOpts) > 0}
	if config != nil {
		raw := config.GetAnnotations()["argocd.argoproj.io/ignore-differences"]
		if raw != "" && yaml.Unmarshal([]byte(raw), &n) != nil {
			n.JSONPointers = nil
		}
	}
	opts := append([]diff.Option{diff.WithLogr(d.log), diff.WithNormalizer(n)}, d.serverOpts...)
	if isBareNamespace(config) {
		opts = append(opts, diff.WithIgnoreMutationWebhook(false))
	}
	return diff.Diff(ctx, config, live, opts...)
}

// Without a tracking label, a name-only Namespace has no managed fields for the webhook filter.
func isBareNamespace(obj *unstructured.Unstructured) bool {
	if obj == nil || !isNamespace(obj.GroupVersionKind()) {
		return false
	}
	return len(obj.GetLabels()) == 0 && len(obj.GetAnnotations()) == 0 &&
		len(obj.GetOwnerReferences()) == 0 && len(obj.GetFinalizers()) == 0 && obj.Object["spec"] == nil
}

// The engine's modification checker expects one diff per target/live pair in input order.
func (d *differ) diffArray(ctx context.Context, configs, lives []*unstructured.Unstructured) (*diff.DiffResultList, []string, error) {
	out := &diff.DiffResultList{Diffs: make([]diff.DiffResult, len(configs))}
	var keys, failures []string
	for i, target := range configs {
		if ctx.Err() != nil {
			break
		}
		dr, err := d.classify(ctx, target, lives[i])
		if err != nil {
			if target == nil {
				target = lives[i]
			}
			key := kube.GetResourceKey(target)
			keys = append(keys, key.String())
			failures = append(failures, key.String()+": "+failureMessage(err.Error()))
			continue
		}
		out.Diffs[i] = *dr
		out.Modified = out.Modified || dr.Modified
	}
	if len(failures) > 0 {
		return nil, keys, errors.New(strings.Join(failures, "; "))
	}
	return out, nil, ctx.Err()
}

// A fresh REST mapper can resolve a kind registered since the last attempt.
func (e *Engine) compareForSync(ctx context.Context, rec sync.ReconciliationResult, serverSide bool) (*diff.DiffResultList, []string, error) {
	d, cleanup, err := e.newDiffer(serverSide, false)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()
	return d.diffArray(ctx, rec.Target, rec.Live)
}

// Display ignores the tracking label; apply compares it to adopt an otherwise identical resource.
func (e *Engine) newDiffer(serverSide, stripLabel bool) (*differ, func(), error) {
	if !serverSide {
		return &differ{stripLabel: stripLabel, log: e.log}, func() {}, nil
	}
	// ManageResources emits kubectl status text, not the predicted object JSON.
	applier, cleanup, err := e.kubectl.ManageServerSideDiffDryRuns(e.cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("preparing server-side diff: %w", err)
	}
	opts := []diff.Option{
		diff.WithServerSideDiff(true),
		diff.WithServerSideDryRunner(diff.NewK8sServerSideDryRunner(applier)),
		diff.WithManager(fieldManager),
	}
	// Only webhook mutation removal needs the parser, which the cache might not have yet.
	if parser := e.clusterCache.GetGVKParser(); parser != nil {
		opts = append(opts, diff.WithGVKParser(parser))
	} else {
		opts = append(opts, diff.WithIgnoreMutationWebhook(false))
	}
	return &differ{serverOpts: opts, stripLabel: stripLabel, log: e.log}, cleanup, nil
}

// The engine normalizes both live and predicted-live objects in place.
type noiseNormalizer struct {
	stripLabel   bool
	stripNoise   bool
	JSONPointers []string `json:"jsonPointers"`
}

func (n noiseNormalizer) Normalize(un *unstructured.Unstructured) error {
	if n.stripNoise {
		stripDiffNoise(un, n.stripLabel)
	}
	if len(n.JSONPointers) == 0 {
		return nil
	}
	data, err := un.MarshalJSON()
	if err != nil {
		return err
	}
	for _, path := range n.JSONPointers {
		op, _ := json.Marshal([]map[string]string{{"op": "remove", "path": path}})
		patch, err := jsonpatch.DecodePatch(op)
		if err != nil {
			continue
		}
		if updated, err := patch.Apply(data); err == nil {
			data = updated
		}
	}
	return un.UnmarshalJSON(data)
}
