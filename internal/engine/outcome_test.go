package engine

import (
	"errors"
	"slices"
	"testing"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
)

func TestPartialSyncOutcome(t *testing.T) {
	cause := errors.New("sync interrupted")
	out, err := syncOutcome([]common.ResourceSyncResult{
		{Status: common.ResultCodeSynced},
		{Status: common.ResultCodePruned},
		{Status: common.ResultCodeSyncFailed, ResourceKey: kube.ResourceKey{Group: "apps", Kind: "Deployment", Namespace: "team-a", Name: "shop"}, Message: "denied"},
		{Status: "unknown"},
		{Status: common.ResultCodeSyncFailed, ResourceKey: kube.ResourceKey{Kind: "Service", Namespace: "api-b", Name: "shop"}, Message: "timed out"},
	}, cause)
	want := []Failure{{Key: "apps/Deployment/team-a/shop", Message: "denied"}, {Key: "/Service/api-b/shop", Message: "timed out"}}
	if err != cause || out.Applied != 2 || out.Pruned != 1 || !slices.Equal(out.Failures, want) {
		t.Errorf("partial outcome = %+v, %v", out, err)
	}
}
