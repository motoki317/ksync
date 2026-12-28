package engine

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/kubectl/pkg/cmd/apply"
)

func result(group, kind, ns, name string, status common.ResultCode, hookPhase common.OperationPhase, msg string) common.ResourceSyncResult {
	return common.ResourceSyncResult{
		ResourceKey: kube.ResourceKey{Group: group, Kind: kind, Namespace: ns, Name: name},
		Status:      status,
		HookPhase:   hookPhase,
		Message:     msg,
	}
}

func TestStripFailedResults(t *testing.T) {
	okRes := result("apps", "Deployment", "team-a", "api", common.ResultCodeSynced, common.OperationSucceeded, "")
	failedApply := result("route.gateway.example.com", "Route", "team-a", "main", common.ResultCodeSyncFailed, common.OperationError, "no matches for kind")
	okHook := result("batch", "Job", "team-a", "migrate-ok", common.ResultCodeSynced, common.OperationSucceeded, "")
	failedHook := result("batch", "Job", "team-a", "migrate-bad", common.ResultCodeSynced, common.OperationFailed, "backoff limit reached")

	got := stripFailedResults([]common.ResourceSyncResult{okRes, failedApply, okHook, failedHook})

	kept := map[string]bool{}
	for _, r := range got {
		kept[r.ResourceKey.Name] = true
	}
	if !kept["api"] || !kept["migrate-ok"] {
		t.Errorf("stripFailedResults dropped a succeeded resource/hook: kept=%v", kept)
	}
	if kept["main"] {
		t.Error("stripFailedResults kept the failed apply — it will short-circuit the retry to Failed")
	}
	if kept["migrate-bad"] {
		t.Error("stripFailedResults kept the failed hook (Status Synced, HookPhase Failed) — it will not be re-run")
	}
}

func TestFailedResult(t *testing.T) {
	cases := []struct {
		name string
		r    common.ResourceSyncResult
		want bool
	}{
		{"apply failure", result("route.gateway.example.com", "Route", "team-a", "main", common.ResultCodeSyncFailed, common.OperationError, "no matches for kind"), true},
		{"failed hook", result("batch", "Job", "team-a", "migrate", common.ResultCodeSynced, common.OperationFailed, "backoff limit reached"), true},
		{"dry-run failure (empty hook phase)", result("apps", "Deployment", "team-a", "api", common.ResultCodeSyncFailed, "", "admission webhook denied"), true},
		{"succeeded resource", result("apps", "Deployment", "team-a", "api", common.ResultCodeSynced, common.OperationSucceeded, ""), false},
		{"completed-successful hook", result("batch", "Job", "team-a", "migrate", common.ResultCodeSynced, common.OperationSucceeded, ""), false},
		{"pending (running, empty phase)", result("apps", "Deployment", "team-a", "api", common.ResultCodeSynced, "", ""), false},
	}
	for _, tc := range cases {
		if got := failedResult(tc.r); got != tc.want {
			t.Errorf("failedResult(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFailureReasonAndKeys_IncludeFailedHook(t *testing.T) {
	failedHook := result("batch", "Job", "team-a", "migrate", common.ResultCodeSynced, common.OperationFailed, "backoff limit reached")

	reason := failureReason("one or more tasks failed", []common.ResourceSyncResult{failedHook})
	for _, want := range []string{"migrate", "backoff limit reached"} {
		if !strings.Contains(reason, want) {
			t.Errorf("failureReason must name the failed hook, got %q (missing %q)", reason, want)
		}
	}
	keys := failedResultKeys([]common.ResourceSyncResult{failedHook})
	if len(keys) != 1 || !strings.Contains(keys[0], "migrate") {
		t.Errorf("failedResultKeys must include the failed hook, got %v", keys)
	}
}

func TestMissingReapply(t *testing.T) {
	m := newMissingReapply()
	var intervals []int
	polls := 0
	for len(intervals) < 6 {
		polls++
		if m.due() {
			intervals = append(intervals, polls)
			polls = 0
		}
	}
	want := []int{3, 6, 12, 24, 30, 30}
	for i := range want {
		if intervals[i] != want[i] {
			t.Errorf("re-apply interval #%d = %d polls, want %d (doubles, clamped at %d)", i, intervals[i], want[i], missingReapplyMax)
		}
	}

	m.reset()
	polls = 0
	for {
		polls++
		if m.due() {
			break
		}
	}
	if polls != missingReapplyPolls {
		t.Errorf("after reset, first re-apply at %d polls, want %d (back to the initial budget)", polls, missingReapplyPolls)
	}
}

func TestInterruptibleWait(t *testing.T) {
	if err := interruptibleWait(context.Background(), time.Millisecond, func() error { return errors.New("must not fire on elapse") }); err != nil {
		t.Errorf("elapsed wait = %v, want nil", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mapped := errors.New("mapped")
	if err := interruptibleWait(ctx, time.Hour, func() error { return mapped }); !errors.Is(err, mapped) {
		t.Errorf("cancelled wait = %v, want the onDone-mapped error", err)
	}
}

func TestStripResultKeys(t *testing.T) {
	a := result("", "ConfigMap", "team-a", "cfg", common.ResultCodeSynced, common.OperationSucceeded, "")
	b := result("route.gateway.example.com", "Route", "team-a", "main", common.ResultCodeSynced, common.OperationSucceeded, "")

	got := stripResultKeys([]common.ResourceSyncResult{a, b}, []string{b.ResourceKey.String()})
	if len(got) != 1 || got[0].ResourceKey.Name != "cfg" {
		t.Errorf("stripResultKeys did not drop the named key: %v", got)
	}
	if same := stripResultKeys([]common.ResourceSyncResult{a, b}, nil); len(same) != 2 {
		t.Errorf("empty key set should not drop anything, got %d", len(same))
	}
}

func TestBackoffDelay(t *testing.T) {
	base, cap := time.Second, 30*time.Second
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
	for i, w := range want {
		streak := i + 1
		if got := backoffDelay(base, cap, streak); got != w {
			t.Errorf("backoffDelay(streak=%d) = %s, want %s", streak, got, w)
		}
	}
}

func TestConvergenceBackoffAndReset(t *testing.T) {
	c := newConvergence(time.Second, 30*time.Second)
	both := []string{"Route/main", "Route/other"}

	if d := c.fail(both, "two failing"); d != time.Second {
		t.Errorf("first failure delay = %s, want 1s", d)
	}
	if d := c.fail(both, "two failing"); d != 2*time.Second {
		t.Errorf("second no-progress delay = %s, want 2s", d)
	}
	if d := c.fail(both, "two failing"); d != 4*time.Second {
		t.Errorf("third no-progress delay = %s, want 4s", d)
	}
	if d := c.fail([]string{"Route/main"}, "one failing"); d != time.Second {
		t.Errorf("strictly shrinking the failing set must reset backoff to base: got %s, want 1s", d)
	}
	if c.retries != 4 {
		t.Errorf("retries = %d, want 4 (every failed attempt counts)", c.retries)
	}
	if c.lastReason != "one failing" {
		t.Errorf("lastReason = %q, want the most recent failure", c.lastReason)
	}
}

func TestStrictSubset(t *testing.T) {
	set := func(ks ...string) map[string]struct{} { return keySet(ks) }
	cases := []struct {
		a, b map[string]struct{}
		want bool
	}{
		{set("a"), set("a", "b"), true},
		{set("a", "b"), set("a", "b"), false},
		{set("a", "c"), set("a", "b"), false},
		{set(), set("a"), true},
		{set("a", "b"), set("a"), false},
	}
	for _, tc := range cases {
		if got := strictSubset(tc.a, tc.b); got != tc.want {
			t.Errorf("strictSubset(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestOperationFailed(t *testing.T) {
	synced := result("apps", "Deployment", "team-a", "api", common.ResultCodeSynced, common.OperationSucceeded, "")
	failed := result("route.gateway.example.com", "Route", "team-a", "main", common.ResultCodeSyncFailed, common.OperationError, "no matches for kind")

	if operationFailed(common.OperationSucceeded, []common.ResourceSyncResult{synced}) {
		t.Error("a clean Succeeded operation must not read as failed")
	}
	if !operationFailed(common.OperationFailed, nil) {
		t.Error("a Failed phase must read as failed")
	}
	if !operationFailed(common.OperationSucceeded, []common.ResourceSyncResult{synced, failed}) {
		t.Error("a SyncFailed result must read as failed even when the phase is Succeeded")
	}
	failedHook := result("batch", "Job", "team-a", "migrate", common.ResultCodeSynced, common.OperationFailed, "backoff limit reached")
	if !operationFailed(common.OperationSucceeded, []common.ResourceSyncResult{failedHook}) {
		t.Error("a failed hook (Status Synced, HookPhase Failed) must read as failed")
	}
}

func TestNotConverged(t *testing.T) {
	timeoutErr := &TimeoutError{App: "shop"}

	deadline, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	<-deadline.Done()
	if got := notConverged(deadline, timeoutErr); got != error(timeoutErr) {
		t.Errorf("on DeadlineExceeded, notConverged = %v, want the timeout error", got)
	}

	cancelled, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if got := notConverged(cancelled, timeoutErr); !errors.Is(got, context.Canceled) {
		t.Errorf("on Canceled, notConverged = %v, want the cancellation (not a timeout)", got)
	}
}

func TestFailFastError(t *testing.T) {
	if got := failFastError("webhook denied the delete").Error(); got != "webhook denied the delete" {
		t.Errorf("failFastError = %q, want the reason verbatim", got)
	}
	if got := failFastError("").Error(); got == "" {
		t.Error("failFastError must never produce an empty message")
	}
}

func TestFailureReason(t *testing.T) {
	failed := result("route.gateway.example.com", "Route", "team-a", "main", common.ResultCodeSyncFailed, common.OperationError, `no matches for kind "Route"`)
	other := result("apps", "Deployment", "team-a", "api", common.ResultCodeSyncFailed, common.OperationError, "admission webhook denied:\nimage must use a digest")

	got := failureReason("one or more tasks failed", []common.ResourceSyncResult{failed, other})
	for _, want := range []string{"Route", "main", "no matches for kind", "Deployment", other.Message} {
		if !strings.Contains(got, want) {
			t.Errorf("failureReason %q missing %q", got, want)
		}
	}

	if got := failureReason("namespace not found", nil); got != "namespace not found" {
		t.Errorf("failureReason fallback = %q, want the phase message", got)
	}
}

func TestHasMissingAndKeys(t *testing.T) {
	pending := []ResourceStatus{
		{Group: "apps", Kind: "Deployment", Namespace: "team-a", Name: "api", Status: "Progressing"},
		{Group: "route.gateway.example.com", Kind: "Route", Namespace: "team-a", Name: "main", Status: "Missing", Message: "not yet created"},
	}
	if !hasMissing(pending) {
		t.Error("hasMissing should see the Missing Route")
	}
	keys := missingKeys(pending)
	if len(keys) != 1 || !strings.Contains(keys[0], "Route") || !strings.Contains(keys[0], "main") {
		t.Errorf("missingKeys = %v, want just the Route", keys)
	}
	if hasMissing([]ResourceStatus{{Kind: "Deployment", Status: "Progressing"}}) {
		t.Error("hasMissing must be false when nothing is Missing")
	}
}

func TestTimeoutError_ReportsRetriesAndLastFailure(t *testing.T) {
	withRetries := &TimeoutError{
		App:         "shop",
		Retries:     4,
		LastFailure: `route.gateway.example.com/Route/team-a/main: no matches for kind "Route"`,
		Pending:     []ResourceStatus{{Kind: "Route", Namespace: "team-a", Name: "main", Status: "Missing", Message: "not yet created"}},
	}
	msg := withRetries.Error()
	for _, want := range []string{"shop", "timed out", "after 4 retries", "last failure", "no matches for kind", "still not healthy"} {
		if !strings.Contains(msg, want) {
			t.Errorf("timeout message %q missing %q", msg, want)
		}
	}

	if one := (&TimeoutError{App: "shop", Retries: 1, LastFailure: "x"}).Error(); !strings.Contains(one, "after 1 retry") || strings.Contains(one, "retries") {
		t.Errorf("single-retry message %q should say '1 retry'", one)
	}

	if none := (&TimeoutError{App: "shop"}).Error(); none != `sync of "shop" timed out before converging` {
		t.Errorf("no-retry message = %q, want the original", none)
	}
}

func TestPatchFailureOmitsSecret(t *testing.T) {
	if got := failureReason("error when applying patch:\nobject data", nil); got != "error when applying patch:" {
		t.Errorf("unexpected multiline failure: %q", got)
	}
	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "data": map[string]any{"key": "b2xk"},
	}}
	live.SetAnnotations(map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "{broken"})
	patcher := apply.Patcher{Mapping: &meta.RESTMapping{GroupVersionKind: live.GroupVersionKind()}}
	_, _, err := patcher.PatchLocal(live, []byte(`{"data":{"key":"bmV3"}}`), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "b2xk") {
		t.Fatalf("expected kubectl to include live data: %v", err)
	}
	failed := []common.ResourceSyncResult{result("", "Secret", "team-a", "shop", common.ResultCodeSyncFailed, "", err.Error())}
	out, _ := syncOutcome(failed, nil)
	for _, msg := range []string{failureReason("", failed), failureReason(err.Error(), nil), out.Failures[0].Message} {
		if strings.Contains(msg, "\n") || !strings.Contains(msg, "invalid JSON document") {
			t.Errorf("expected only the patch cause, got %q", msg)
		}
	}
}
