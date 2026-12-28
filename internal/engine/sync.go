package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/hook"
	syncresource "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/resource"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/apimachinery/pkg/util/wait"
)

// Match the engine's polling cadence while waiting for hooks or wave health.
const operationRefresh = time.Second

type SyncOptions struct {
	// Prune deletes tracked, eligible live resources missing from the target.
	Prune bool
	// Namespace defaults namespaced targets and is created on sync if absent.
	Namespace string
	// Force reruns hooks even without a diff. Degraded hooks rerun regardless.
	Force bool
	// OnWait reports nonempty pending sets while applying waves and waiting for final health.
	OnWait func(pending []ResourceStatus)
	// OnRetry reports each failed attempt and the first clean apply after a failure streak.
	OnRetry func(ev RetryEvent)
	// ServerSide uses dry-run predictions for the initial apply set. Later health polls
	// use a client diff to avoid an API round trip per resource per poll.
	ServerSide bool
	// AllowEmpty permits pruning eligible resources on an empty render. Only destroy opts in.
	AllowEmpty bool
	// FailFast returns the first operation failure so destroy does not retry a denied deletion.
	FailFast bool
}

type ResourceStatus struct {
	Group, Kind, Namespace, Name string
	// Missing means the cache has not observed the target yet.
	Status  string
	Message string
}

func (r ResourceStatus) key() kube.ResourceKey {
	return kube.NewResourceKey(r.Group, r.Kind, r.Namespace, r.Name)
}

// ShortName omits group and namespace for the live wait line.
func (r ResourceStatus) ShortName() string { return r.Kind + "/" + r.Name }

// Line includes only the identity for controllers shown for their events rather than their health.
func (r ResourceStatus) Line() string {
	k := r.key()
	if r.Status == "" {
		return k.String()
	}
	line := k.String() + ": " + r.Status
	if r.Message != "" {
		line += " — " + r.Message
	}
	return line
}

// Callers can use errors.As with TimeoutError to gather diagnostics for a missed health deadline.
type TimeoutError struct {
	App     string
	Pending []ResourceStatus
	// Retries counts attempts retried before the deadline. LastFailure is empty if only health timed out.
	Retries     int
	LastFailure string
}

func (e *TimeoutError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "sync of %q timed out", e.App)
	if e.Retries > 0 {
		fmt.Fprintf(&b, " after %d %s", e.Retries, retryNoun(e.Retries))
	}
	if e.LastFailure != "" {
		fmt.Fprintf(&b, "; last failure: %s", e.LastFailure)
	}
	switch {
	case len(e.Pending) > 0:
		fmt.Fprintf(&b, "; still not healthy:\n  %s", strings.Join(statusLines(e.Pending), "\n  "))
	case e.Retries == 0 && e.LastFailure == "":
		b.WriteString(" before converging")
	}
	return b.String()
}

// EmptyRenderError distinguishes a refused whole-app prune from an apply failure.
type EmptyRenderError struct {
	App  string
	Live int
}

func (e *EmptyRenderError) Error() string {
	return fmt.Sprintf("%s rendered 0 resources but manages %d live resource(s); refusing to prune them all. Fix the kustomization, or run `ksync destroy %s` to remove the app intentionally.", e.App, e.Live, e.App)
}

func refusesEmptyPrune(targetLen, liveLen int, opts SyncOptions) bool {
	return targetLen == 0 && opts.Prune && !opts.AllowEmpty && liveLen > 0
}

// Sync makes the cluster state of one app match the given rendered resources,
// with ArgoCD semantics: server-side apply, hook phases and waves from the
// resource annotations, health-gated PostSync, and tracking-label-scoped
// prune.
func (e *Engine) Sync(ctx context.Context, app string, resources []*unstructured.Unstructured, opts SyncOptions) (Outcome, error) {
	return syncOutcome(e.sync(ctx, app, resources, opts))
}

func (e *Engine) sync(ctx context.Context, app string, resources []*unstructured.Unstructured, opts SyncOptions) ([]common.ResourceSyncResult, error) {
	target := StampTracking(app, resources)
	isManaged := appManaged(app)

	if len(target) == 0 && opts.Prune && !opts.AllowEmpty {
		live, err := e.clusterCache.GetManagedLiveObjs(target, isManaged)
		if err != nil {
			return nil, fmt.Errorf("reading live state of %q: %w", app, err)
		}
		if refusesEmptyPrune(len(target), len(live), opts) {
			return nil, &EmptyRenderError{App: app, Live: len(live)}
		}
	}

	// Fill before hashing: generated hook names depend on the revision of the target we apply.
	fillDefaultNamespace(target, opts.Namespace, e.clusterCache.IsNamespaced)

	if err := e.ensureReferencedNamespaces(ctx, target, opts.Namespace); err != nil {
		return nil, fmt.Errorf("preparing namespaces for %q: %w", app, err)
	}

	// GitOpsEngine.Sync reuses its initial snapshot and cannot see hooks created during sync.
	// Refresh live state each cycle and carry results forward so completed tasks do not rerun.
	revision := revision(target)
	startedAt := metav1.Now()
	var phase common.OperationPhase
	var message string
	var results []common.ResourceSyncResult
	// Decide once: a quiet second diff does not mean a running hook has finished.
	// Force and degraded hooks override an initially quiet diff.
	skipHooks := false
	firstReconcile := true
	// Later polls realign the diff as live objects change. A client diff avoids repeated dry-runs,
	// though a later wave can harmlessly reapply a server-pruned field.
	var ssd *differ
	if opts.ServerSide {
		d, cleanup, err := e.applyDiffer(true)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		ssd = d
	}
	// Cancel between cycles so interrupted applies do not skip hook cleanup or lose timeout diagnostics.
	engineCtx := context.WithoutCancel(ctx)
	conv := newConvergence(retryBase, retryCap)
	recovered := false
	miss := newMissingReapply()
	existing := make(map[kube.ResourceKey]schema.GroupVersionKind)
converge:
	for {
		// Recheck scope each cycle: the cache can learn a CRD's scope after registration.
		// Until then a namespaced target has the wrong key for the health check.
		fillDefaultNamespace(target, opts.Namespace, e.clusterCache.IsNamespaced)
		live, err := e.clusterCache.GetManagedLiveObjs(target, isManaged)
		if err != nil {
			return results, fmt.Errorf("reading live state of %q: %w", app, err)
		}
		if opts.Prune && opts.AllowEmpty && len(target) == 0 {
			for key, obj := range live {
				option := syncresource.GetAnnotationOptionValue(obj, common.AnnotationSyncOptions, common.SyncOptionDelete)
				if (option != nil && *option == common.SyncValueFalse) || syncresource.HasAnnotationOption(obj, "helm.sh/resource-policy", "keep") {
					delete(live, key)
					continue
				}
				if !hook.IsHook(obj) {
					continue
				}
				if err := e.releaseHook(ctx, obj); err != nil {
					return results, fmt.Errorf("removing hook finalizer from %s: %w", key.String(), err)
				}
				// The engine skips hooks during prune, but destroy also owns interrupted hooks.
				unstructured.RemoveNestedField(obj.Object, "metadata", "annotations", common.AnnotationKeyHook)
				unstructured.RemoveNestedField(obj.Object, "metadata", "annotations", "helm.sh/hook")
			}
		}
		recRes := sync.Reconcile(target, live, opts.Namespace, e.clusterCache)
		var diffRes *diff.DiffResultList
		if firstReconcile && ssd != nil {
			diffRes, err = ssd.diffArray(engineCtx, recRes.Target, recRes.Live)
		} else {
			diffRes, err = diff.DiffArray(engineCtx, recRes.Target, recRes.Live, diff.WithLogr(e.log))
		}
		if err != nil {
			return results, fmt.Errorf("diffing %q: %w", app, err)
		}
		if firstReconcile {
			for i, obj := range recRes.Live {
				if obj != nil && recRes.Target[i] != nil {
					existing[kube.GetResourceKey(obj)] = obj.GroupVersionKind()
				}
			}
			skipHooks = !opts.Force && !diffRes.Modified && !hasDegradedHook(target, live)
			firstReconcile = false
		}

		refresh := operationRefresh
		syncCtx, cleanup, err := sync.NewSyncContext(revision, recRes, e.cfg, e.cfg, e.kubectl, opts.Namespace,
			sync.WithLogr(e.log),
			sync.WithPrune(opts.Prune),
			// Without a custom health check, a wave can advance as soon as its CR exists.
			sync.WithHealthOverride(resourceHealth),
			sync.WithServerSideApply(true),
			sync.WithServerSideApplyManager(fieldManager),
			// Registering the modifier enables destination namespace creation.
			sync.WithNamespaceModifier(createNamespaceIfMissing),
			// ApplyOutOfSyncOnly avoids API calls for unchanged resources.
			sync.WithResourceModificationChecker(true, diffRes),
			sync.WithSkipHooks(skipHooks),
			sync.WithSyncWaveHook(func(_ common.SyncPhase, _ int, final bool) error {
				// Give controllers time to observe the new spec before the next wave checks health.
				if !final {
					refresh = 2 * time.Second
				}
				return nil
			}),
			// Preserve completed tasks across reconciles so hooks do not run twice.
			sync.WithInitialState(phase, message, results, startedAt),
		)
		if err != nil {
			return results, fmt.Errorf("preparing sync of %q: %w", app, err)
		}
		syncCtx.Sync(engineCtx)
		phase, message, results = syncCtx.GetState()
		cleanup()

		if !phase.Completed() {
			if refresh == operationRefresh && opts.OnWait != nil {
				if p := e.pendingHealth(unhealthyStatus, target, isManaged); len(p) > 0 {
					opts.OnWait(p)
				}
			}
			if err := interruptibleWait(ctx, refresh, func() error {
				return notConverged(ctx, e.timeoutError(app, target, isManaged, conv.retries, conv.lastReason))
			}); err != nil {
				return results, err
			}
			continue converge
		}

		if operationFailed(phase, results) {
			reason := failureReason(message, results)
			if opts.FailFast {
				return results, failFastError(reason)
			}
			// A fresh REST mapper on retry can resolve a kind registered since the last attempt.
			recovered = false
			delay := conv.fail(failedResultKeys(results), reason)
			if opts.OnRetry != nil {
				opts.OnRetry(RetryEvent{NextDelay: delay, Reason: reason, Retries: conv.retries})
			}
			results = stripFailedResults(results)
			phase, message = common.OperationRunning, ""
			if err := interruptibleWait(ctx, delay, func() error {
				return notConverged(ctx, e.timeoutError(app, target, isManaged, conv.retries, conv.lastReason))
			}); err != nil {
				return results, err
			}
			continue converge
		}

		if !recovered && conv.retries > 0 {
			recovered = true
			if opts.OnRetry != nil {
				opts.OnRetry(RetryEvent{Recovered: true, Retries: conv.retries})
			}
		}

		// A status update during the diff can advance the watch without reflecting the apply.
		applied, err := appliedVersions(existing, results)
		if err != nil {
			return results, err
		}
		if len(applied) > 0 {
			e.waitForAppliedVersions(ctx, existing, applied)
			if ctx.Err() != nil {
				return results, notConverged(ctx, e.timeoutError(app, target, isManaged, conv.retries, conv.lastReason))
			}
		}

		// The engine reports success when it applies the final wave. Dependents need that wave healthy.
		for {
			pending := e.pendingHealth(appHealth, target, isManaged)
			if len(pending) == 0 {
				return results, nil
			}
			if opts.OnWait != nil {
				opts.OnWait(pending)
			}
			// A stale REST mapping can leave a target missing after apply. Give the cache time
			// to catch up before dropping the successful result and reapplying with a fresh mapping.
			if hasMissing(pending) {
				if miss.due() {
					results = stripResultKeys(results, missingKeys(pending))
					phase, message = common.OperationRunning, ""
					continue converge
				}
			} else {
				miss.reset()
			}
			if err := interruptibleWait(ctx, operationRefresh, func() error {
				return notConverged(ctx, notHealthyError(app, pending, conv.retries, conv.lastReason))
			}); err != nil {
				return results, err
			}
		}
	}
}

func appliedVersions(existing map[kube.ResourceKey]schema.GroupVersionKind, results []common.ResourceSyncResult) (map[kube.ResourceKey]string, error) {
	versions := make(map[kube.ResourceKey]string)
	for _, r := range results {
		key := r.ResourceKey
		gvk, ok := existing[key]
		if !ok {
			key.Namespace = ""
			gvk, ok = existing[key]
		}

		if !ok || r.Status != common.ResultCodeSynced {
			continue
		}
		if health.GetHealthCheckFunc(gvk) == nil {
			script, err := healthScript(gvk.GroupKind())
			if err != nil {
				return nil, err
			}
			if len(script) == 0 {
				continue
			}
		}
		versions[key] = ""
	}
	return versions, nil
}

func (e *Engine) waitForAppliedVersions(ctx context.Context, existing map[kube.ResourceKey]schema.GroupVersionKind, applied map[kube.ResourceKey]string) {
	stale := func(r *cache.Resource) bool {
		want, ok := applied[r.ResourceKey()]
		if !ok || want == r.ResourceVersion {
			return false
		}
		cmp, err := resourceversion.CompareResourceVersion(r.ResourceVersion, want)
		return err != nil || cmp < 0
	}
	// A failed read or a lagging watch should not turn a successful apply into a failure.
	_ = wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 2*time.Second, true, func(ctx context.Context) (bool, error) {
		ready := true
		for key, version := range applied {
			if version != "" {
				continue
			}
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			obj, err := e.kubectl.GetResource(ctx, e.cfg, existing[key], key.Name, key.Namespace)
			switch {
			case apierrors.IsNotFound(err):
				delete(applied, key)
			case err != nil:
				ready = false
			default:
				applied[key] = obj.GetResourceVersion()
			}
		}
		return ready && (len(applied) == 0 || len(e.clusterCache.FindResources("", stale)) == 0), nil
	})
}

func (e *Engine) releaseHook(ctx context.Context, obj *unstructured.Unstructured) error {
	prune := syncresource.GetAnnotationOptionValue(obj, common.AnnotationSyncOptions, common.SyncOptionPrune)
	if prune != nil && (*prune == common.SyncValueFalse || *prune == common.SyncValueConfirm) {
		return nil
	}
	finalizers := obj.GetFinalizers()
	i := slices.Index(finalizers, hook.HookFinalizer)
	if i < 0 {
		return nil
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"resourceVersion": obj.GetResourceVersion(),
		"finalizers":      slices.Delete(finalizers, i, i+1),
	}})
	if err != nil {
		return err
	}
	_, err = e.kubectl.PatchResource(ctx, e.cfg, obj.GroupVersionKind(), obj.GetName(), obj.GetNamespace(), types.MergePatchType, patch)
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func failFastError(reason string) error {
	if reason == "" {
		reason = "operation did not succeed"
	}
	return errors.New(reason)
}

func (e *Engine) timeoutError(app string, target []*unstructured.Unstructured, isManaged func(*cache.Resource) bool, retries int, lastFailure string) error {
	return notHealthyError(app, e.unhealthyManaged(target, isManaged), retries, lastFailure)
}

func notHealthyError(app string, pending []ResourceStatus, retries int, lastFailure string) error {
	return &TimeoutError{App: app, Pending: pending, Retries: retries, LastFailure: lastFailure}
}

func notConverged(ctx context.Context, timeoutErr error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return timeoutErr
	}
	return ctx.Err()
}

type healthCheck func(kube.ResourceKey, *unstructured.Unstructured) (ResourceStatus, bool)

func appHealth(key kube.ResourceKey, live *unstructured.Unstructured) (ResourceStatus, bool) {
	if live.GetAnnotations()["argocd.argoproj.io/ignore-healthcheck"] == "true" {
		return ResourceStatus{}, false
	}
	return unhealthyStatus(key, live)
}

// An unobserved target still holds the gate. Hooks are exempt because their
// delete policy can remove them after success.
func (e *Engine) pendingHealth(check healthCheck, target []*unstructured.Unstructured, isManaged func(*cache.Resource) bool) []ResourceStatus {
	lives, err := e.clusterCache.GetManagedLiveObjs(target, isManaged)
	if err != nil {
		return []ResourceStatus{{Name: "live state", Status: "Unknown", Message: fmt.Sprintf("reading live state: %v", err)}}
	}
	return pending(check, target, lives)
}

func pending(check healthCheck, target []*unstructured.Unstructured, lives map[kube.ResourceKey]*unstructured.Unstructured) []ResourceStatus {
	var out []ResourceStatus
	for _, t := range target {
		if hook.IsHook(t) || hook.Skip(t) {
			continue
		}
		key := kube.GetResourceKey(t)
		live := lives[key]
		if live == nil {
			out = append(out, ResourceStatus{
				Group: key.Group, Kind: key.Kind, Namespace: key.Namespace, Name: key.Name,
				Status: "Missing", Message: "not yet created",
			})
			continue
		}
		if rs, ok := check(key, live); ok {
			out = append(out, rs)
		}
	}
	sortStatuses(out)
	return out
}

// An assessment error must hold the gate rather than signal readiness.
func unhealthyStatus(key kube.ResourceKey, live *unstructured.Unstructured) (ResourceStatus, bool) {
	h, err := health.GetResourceHealth(live, resourceHealth)
	if err != nil {
		return ResourceStatus{
			Group: key.Group, Kind: key.Kind, Namespace: key.Namespace, Name: key.Name,
			Status: string(health.HealthStatusUnknown), Message: strings.TrimSpace(err.Error()),
		}, true
	}
	if h == nil || h.Status == "" || h.Status == health.HealthStatusHealthy || h.Status == health.HealthStatusSuspended {
		return ResourceStatus{}, false
	}
	return ResourceStatus{
		Group: key.Group, Kind: key.Kind, Namespace: key.Namespace, Name: key.Name,
		Status: string(h.Status), Message: strings.TrimSpace(h.Message),
	}, true
}

func sortStatuses(ss []ResourceStatus) {
	sort.Slice(ss, func(i, j int) bool { return ss[i].Line() < ss[j].Line() })
}

func statusLines(ss []ResourceStatus) []string {
	lines := make([]string, len(ss))
	for i, s := range ss {
		lines[i] = s.Line()
	}
	return lines
}

func hasDegradedHook(target []*unstructured.Unstructured, live map[kube.ResourceKey]*unstructured.Unstructured) bool {
	for _, t := range target {
		if !hook.IsHook(t) {
			continue
		}
		obj := live[kube.GetResourceKey(t)]
		if obj == nil {
			continue
		}
		h, err := health.GetResourceHealth(obj, resourceHealth)
		if err != nil || h == nil {
			continue
		}
		if h.Status == health.HealthStatusDegraded {
			return true
		}
	}
	return false
}

func (e *Engine) unhealthyManaged(target []*unstructured.Unstructured, isManaged func(*cache.Resource) bool) []ResourceStatus {
	lives, err := e.clusterCache.GetManagedLiveObjs(target, isManaged)
	if err != nil {
		return nil
	}
	return unhealthyStatuses(lives)
}

func unhealthyStatuses(lives map[kube.ResourceKey]*unstructured.Unstructured) []ResourceStatus {
	var out []ResourceStatus
	for key, obj := range lives {
		if rs, ok := unhealthyStatus(key, obj); ok {
			out = append(out, rs)
		}
	}
	sortStatuses(out)
	return out
}

// AppDegraded reports only Degraded managed resources, not rollouts still in progress.
func (e *Engine) AppDegraded(app, namespace string, objects []*unstructured.Unstructured) []string {
	target := StampTracking(app, objects)
	fillDefaultNamespace(target, namespace, e.clusterCache.IsNamespaced)
	isManaged := appManaged(app)
	lives, err := e.clusterCache.GetManagedLiveObjs(target, isManaged)
	if err != nil {
		return nil
	}
	return degradedLines(lives)
}

// A stuck StatefulSet can stay Progressing because it has no progress deadline.
func degradedLines(lives map[kube.ResourceKey]*unstructured.Unstructured) []string {
	var degraded []ResourceStatus
	for key, obj := range lives {
		if rs, ok := appHealth(key, obj); ok && rs.Status == string(health.HealthStatusDegraded) {
			degraded = append(degraded, rs)
		}
	}
	sortStatuses(degraded)
	return statusLines(degraded)
}

// Leave unknown scopes alone: the engine resolves them again at task creation.
func fillDefaultNamespace(objs []*unstructured.Unstructured, namespace string, isNamespaced func(gk schema.GroupKind) (bool, error)) {
	for _, obj := range objs {
		namespaced, err := isNamespaced(obj.GroupVersionKind().GroupKind())
		if err != nil {
			continue
		}
		if !namespaced {
			obj.SetNamespace("")
		} else if obj.GetNamespace() == "" {
			obj.SetNamespace(namespace)
		}
	}
}

// Returning true for an existing namespace would overwrite its metadata.
func createNamespaceIfMissing(_, live *unstructured.Unstructured) (bool, error) {
	return live == nil, nil
}

// The engine creates only the destination namespace. Create other referenced namespaces
// without a tracking label so this app does not claim them.
func (e *Engine) ensureReferencedNamespaces(ctx context.Context, target []*unstructured.Unstructured, own string) error {
	seen := map[string]bool{own: true, "": true}
	for _, t := range target {
		ns := t.GetNamespace()
		if seen[ns] {
			continue
		}
		seen[ns] = true
		_, err := e.kclient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: ns},
		}, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating namespace %q: %w", ns, err)
		}
	}
	return nil
}

// StampTracking copies objects so callers can reuse the originals.
func StampTracking(app string, objs []*unstructured.Unstructured) []*unstructured.Unstructured {
	out := make([]*unstructured.Unstructured, len(objs))
	for i, obj := range objs {
		c := obj.DeepCopy()
		if trackable(c.GroupVersionKind()) {
			labels := c.GetLabels()
			if labels == nil {
				labels = make(map[string]string, 1)
			}
			labels[TrackingLabel] = app
			c.SetLabels(labels)
		}
		out[i] = c
	}
	return out
}

// Hash working-tree manifests rather than a commit. JSON sorts map keys for a stable revision.
func revision(objs []*unstructured.Unstructured) string {
	h := sha256.New()
	for _, o := range objs {
		b, _ := json.Marshal(o.Object)
		h.Write(b)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}
