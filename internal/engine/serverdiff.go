package engine

import (
	"fmt"

	"github.com/argoproj/argo-cd/gitops-engine/pkg/diff"
	"github.com/argoproj/argo-cd/gitops-engine/pkg/utils/kube"
	"github.com/argoproj/argo-cd/gitops-engine/pkg/utils/tracing"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A server dry-run accounts for API server defaults and field pruning that can look like drift.
type differ struct {
	serverSide bool
	serverOpts []diff.Option
	stripLabel bool
	log        logr.Logger
}

// The engine masks Secret values on successful server-side updates, not on shallow
// creates, prunes or client-side fallback. Only skip display masking in the first case.
func (d *differ) classify(config, live *unstructured.Unstructured) (dr *diff.DiffResult, serverMasked bool, err error) {
	if d.serverSide {
		opts := append([]diff.Option{diff.WithLogr(d.log), diff.WithNormalizer(noiseNormalizer{stripLabel: d.stripLabel})}, d.serverOpts...)
		r, e := diff.Diff(config, live, opts...)
		if e == nil {
			return r, config != nil && live != nil, nil
		}
		d.log.V(1).Info("server-side diff failed; using client-side for this resource", "error", e.Error())
	}
	r, e := diff.Diff(normalizeForDiff(config, d.stripLabel), normalizeForDiff(live, d.stripLabel), diff.WithLogr(d.log))
	return r, false, e
}

// The engine's modification checker expects one diff per target/live pair in input order.
func (d *differ) diffArray(configs, lives []*unstructured.Unstructured) (*diff.DiffResultList, error) {
	out := &diff.DiffResultList{Diffs: make([]diff.DiffResult, len(configs))}
	for i := range configs {
		dr, _, err := d.classify(configs[i], lives[i])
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
		return &differ{serverSide: false, stripLabel: stripLabel, log: e.log}, func() {}, nil
	}
	// Server-side diff needs predicted-object JSON. ManageResources emits kubectl status
	// text instead, which forces a client-side fallback.
	applier, cleanup, err := kube.ManageServerSideDiffDryRuns(e.cfg, e.clusterCache.GetOpenAPISchema(), tracing.NopTracer{}, e.log, nil)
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
	return &differ{serverSide: true, serverOpts: opts, stripLabel: stripLabel, log: e.log}, cleanup, nil
}

// The engine normalizes both live and predicted-live objects in place.
type noiseNormalizer struct{ stripLabel bool }

func (n noiseNormalizer) Normalize(un *unstructured.Unstructured) error {
	if un != nil {
		stripDiffNoise(un, n.stripLabel)
	}
	return nil
}
