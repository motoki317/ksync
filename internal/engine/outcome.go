package engine

import "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"

type Outcome struct {
	Applied, Pruned int
	Failures        []Failure
}

type Failure struct{ Key, Message string }

func syncOutcome(results []common.ResourceSyncResult, err error) (Outcome, error) {
	var out Outcome
	for _, r := range results {
		switch r.Status {
		case common.ResultCodePruned:
			out.Pruned++
		case common.ResultCodeSyncFailed:
			out.Failures = append(out.Failures, Failure{Key: r.ResourceKey.String(), Message: failureMessage(r.Message)})
		default:
			out.Applied++
		}
	}
	return out, err
}
