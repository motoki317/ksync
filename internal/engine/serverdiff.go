package engine

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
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
	opts := []diff.Option{diff.WithLogr(d.log), diff.WithNormalizer(n)}
	if len(d.serverOpts) > 0 {
		r, e := diff.Diff(ctx, config, live, append(opts, d.serverOpts...)...)
		if e == nil {
			return r, nil
		}
		d.log.V(1).Info("server-side diff failed; using client-side for this resource", "error", e.Error())
	}
	return diff.Diff(ctx, config, live, opts...)
}

// The engine's modification checker expects one diff per target/live pair in input order.
func (d *differ) diffArray(ctx context.Context, configs, lives []*unstructured.Unstructured) (*diff.DiffResultList, error) {
	out := &diff.DiffResultList{Diffs: make([]diff.DiffResult, len(configs))}
	for i := range configs {
		dr, err := d.classify(ctx, configs[i], lives[i])
		if err != nil {
			return nil, err
		}
		out.Diffs[i] = *dr
		if dr.Modified {
			out.Modified = true
		}
	}
	return out, nil
}

// Display ignores the tracking label; apply compares it to adopt an otherwise identical resource.
func (e *Engine) displayDiffer(serverSide bool) (*differ, func(), error) {
	return e.newDiffer(serverSide, true)
}

func (e *Engine) applyDiffer(serverSide bool) (*differ, func(), error) {
	return e.newDiffer(serverSide, false)
}

func (e *Engine) newDiffer(serverSide, stripLabel bool) (*differ, func(), error) {
	if !serverSide {
		return &differ{stripLabel: stripLabel, log: e.log}, func() {}, nil
	}
	// Server-side diff needs predicted-object JSON. ManageResources emits kubectl status
	// text instead, which forces a client-side fallback.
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
