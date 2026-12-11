package loop

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/motoki317/ksync/internal/build"
	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/render"
	"github.com/motoki317/ksync/internal/schedule"
	"github.com/motoki317/ksync/internal/ui"
	"github.com/motoki317/ksync/internal/watch"
)

// Applied counts only changed objects. Degraded counts live resources still Degraded after sync.
type SyncStats struct{ Applied, Pruned, Failed, Degraded int }

func (s *SyncStats) Add(o SyncStats) {
	s.Applied += o.Applied
	s.Pruned += o.Pruned
	s.Failed += o.Failed
	s.Degraded += o.Degraded
}

// SyncFunc applies one app's rendered objects and reports the outcome.
type SyncFunc func(ctx context.Context, app string, objects []*unstructured.Unstructured) (SyncStats, error)

// BuildFunc receives the owning app and one batch (a single entry or dirty group members).
// Return full content-addressed image refs in input order.
type BuildFunc func(ctx context.Context, app string, builds []config.Build) ([]string, error)

// DeployOnly requests a redeploy without rebuilding an image.
const DeployOnly = -1

// For a build, Build indexes the entry and Label names it. For DeployOnly, Label names the app.
type PendingItem struct {
	App   string
	Build int
	Label string
}

// An empty selection skips the pending work. An aborted picker returns Reask instead of a selection.
type Decision struct {
	Selected []PendingItem
	Reask    bool
}

// Gate holds incremental changes until the loop is idle and the user selects them.
// A nil Gate rebuilds automatically.
type Gate struct {
	// Ask must return without blocking. The loop waits for a decision before asking again.
	Ask func([]PendingItem)
	// Abort dismisses a stale prompt. It does nothing without an open prompt.
	// Leave Abort nil to keep the prompt open when more changes arrive.
	Abort     func()
	Decisions <-chan Decision
}

type Options struct {
	Debounce    time.Duration // default 200ms
	MaxParallel int           // 0 = no limit (matches schedule.Options)
	RetryBase   time.Duration // default 1s
	RetryMax    time.Duration // default 2m
	Render      render.Options
	// WorkDir is the config file's directory, used for ${KSYNC_WORKDIR} in patch values.
	WorkDir string
	Build   BuildFunc // required even for overridden builds, which can be taken over
	// Overrides maps build entry Image to the ref deployed instead of a startup build.
	// The first accepted source edit drops that override and rebuilds from source.
	Overrides map[string]render.Image
	// NeededBuilds includes owners outside the loop. They supply overrides but are not built or watched.
	NeededBuilds map[string][]config.BuildRef
	Log          logr.Logger
	// OnRender receives patched consumer repos before injection so notes match manifest refs.
	OnRender func(app string, referenced map[string]bool)
	// Report receives stats and elapsed time for a successful sync. Without it the loop logs the result.
	Report func(app string, stats SyncStats, took time.Duration)
	// OnError runs once per failed build, render, or sync instead of Report,
	// so the caller can close the progress display before retry.
	OnError func(app string, err error)
	// Receiving on Resync schedules all apps again. A nil channel disables it.
	Resync <-chan struct{}
	Gate   *Gate
	// OnIdle runs on the loop goroutine after all batch reports, with the batch's elapsed time.
	// Held or skipped changes alone do not count as a batch.
	OnIdle func(took time.Duration)
}

func (o *Options) applyDefaults() {
	if o.Debounce <= 0 {
		o.Debounce = 200 * time.Millisecond
	}
	if o.RetryBase <= 0 {
		o.RetryBase = time.Second
	}
	if o.RetryMax <= 0 {
		o.RetryMax = 2 * time.Minute
	}
	if o.Log.GetSink() == nil {
		o.Log = logr.Discard()
	}
	if o.OnError == nil {
		o.OnError = func(string, error) {}
	}
}

type buildState struct {
	scope    *build.Scope
	dirty    bool
	tag      string
	override *render.Image
}

// Run converges all apps at startup, then watches for changes until ctx is canceled.
// It builds non-overridden entries at startup rather than persisting build state.
func Run(ctx context.Context, apps []config.App, syncFn SyncFunc, opts Options) error {
	opts.applyDefaults()
	log := opts.Log
	renderer := render.New(opts.Render)

	byName := make(map[string]config.App, len(apps))
	scheduleApps := make([]schedule.App, len(apps)) // deploy phase: needs-gated
	var buildApps []schedule.App                    // build phase: no needs edges
	hasBuild := make(map[string]bool, len(apps))    // apps with ≥1 build entry (some may be overridden)
	buildable := make(map[string]bool, len(apps))   // apps with ≥1 entry to build at startup (not overridden)
	for i, a := range apps {
		byName[a.Name] = a
		scheduleApps[i] = schedule.App{Name: a.Name, Needs: a.Needs}
		for j := range a.Build {
			hasBuild[a.Name] = true
			if _, ov := opts.Overrides[a.Build[j].Image]; !ov {
				buildable[a.Name] = true
			}
		}
		// Register every build-declaring app in the build scheduler, even one whose
		// every entry is currently overridden: a later takeover (a source edit that
		// drops the override) rebuilds it locally, and MarkDirty on an unregistered
		// app is a silent no-op — which would gate that app's deploy forever, waiting
		// on a build that never schedules. For the same reason a build func is
		// required whenever an app declares builds, overridden or not.
		if hasBuild[a.Name] {
			if opts.Build == nil {
				return fmt.Errorf("app %s declares builds but no build function is configured", a.Name)
			}
			buildApps = append(buildApps, schedule.App{Name: a.Name})
		}
	}
	consumers := make(map[string][]string)
	for _, app := range apps {
		for _, ref := range opts.NeededBuilds[app.Name] {
			if _, selected := byName[ref.App]; selected {
				consumers[ref.Image] = append(consumers[ref.Image], app.Name)
			}
		}
	}

	builds := make(map[string][]buildState, len(apps))
	deriveScopes := func(app config.App) {
		states := builds[app.Name]
		for j := range states {
			scope, err := build.WatchScope(app.Build[j])
			if err != nil {
				log.Error(err, "Deriving build watch scope; watching without ignore rules", "app", app.Name, "image", app.Build[j].Image)
			}
			states[j].scope = scope
		}
	}
	for _, a := range apps {
		states := make([]buildState, len(a.Build))
		for j := range states {
			if ov, ok := opts.Overrides[a.Build[j].Image]; ok {
				o := ov
				states[j].override = &o
			} else {
				states[j].dirty = true
			}
		}
		builds[a.Name] = states
		deriveScopes(a)
	}

	appRoots := make([]watch.AppRoots, len(apps))
	rebuildRoots := func(i int) {
		app := apps[i]
		roots := []string{app.Path}
		deps, err := watch.DependencyRoots(app.Path)
		if err != nil {
			log.Error(err, "Deriving dependency roots; watching the app dir only", "app", app.Name)
		}
		appRoots[i] = watch.AppRoots{App: app.Name, Roots: append(roots, deps...)}
	}
	for i := range apps {
		rebuildRoots(i)
	}
	mappingEntries := func() []watch.AppRoots {
		entries := append([]watch.AppRoots{}, appRoots...)
		for _, a := range apps {
			for j, st := range builds[a.Name] {
				entries = append(entries, watch.AppRoots{
					App:    buildKey(a.Name, j),
					Roots:  st.scope.Roots,
					Ignore: st.scope.Ignored,
				})
			}
		}
		return entries
	}
	watchRoots := func() []watch.Root {
		var roots []watch.Root
		for _, ar := range appRoots {
			for _, r := range ar.Roots {
				roots = append(roots, watch.Root{Path: r})
			}
		}
		for _, a := range apps {
			for _, st := range builds[a.Name] {
				for _, r := range st.scope.Roots {
					roots = append(roots, watch.Root{Path: r, Skip: st.scope.SkipDir})
				}
			}
		}
		return roots
	}
	mapping := watch.NewMapping(mappingEntries())

	watcher, err := watch.NewWatcher(watchRoots())
	if err != nil {
		return err
	}
	defer func() { _ = watcher.Close() }()

	schedOpts := schedule.Options{
		Debounce:    opts.Debounce,
		MaxParallel: opts.MaxParallel,
		RetryBase:   opts.RetryBase,
		RetryMax:    opts.RetryMax,
	}
	// Builds need no dependencies and have a separate budget so they can overlap deploys.
	// Deploys wait for healthy dependencies and for their own pending builds.
	buildSched := schedule.New(schedOpts, buildApps)
	deploySched := schedule.New(schedOpts, scheduleApps)

	// building tracks apps with a build goroutine in flight; together with any
	// still-dirty build entry it is the deploy's external gate.
	building := make(map[string]bool, len(apps))
	buildPending := func(app string) bool {
		if building[app] {
			return true
		}
		for j := range builds[app] {
			if builds[app][j].dirty {
				return true
			}
		}
		return false
	}
	deploySched.SetExternalBlock(buildPending)

	now := time.Now()
	for _, a := range apps {
		deploySched.MarkDirty(a.Name, now)
		if buildable[a.Name] {
			buildSched.MarkDirty(a.Name, now)
		}
	}

	// resyncAll marks every app for a full rebuild-and-redeploy. It re-dirties each
	// still-buildable entry as well as redeploying, because the callers (a
	// programmatic Resync, a dropped-event recovery) cannot trust the dirty set: a
	// missed edit may have been a build source, so redeploying alone would ship the
	// stale tag. An overridden entry is left untouched — takeover is triggered only
	// by a real source change, never by a resync — so a resync just redeploys the
	// override. Whether to dirty the build scheduler is recomputed here from the
	// current override state rather than the startup snapshot, because takeover
	// changes an entry's override at runtime: an app that has since taken over an
	// entry must rebuild it on resync, and one still fully overridden must not
	// schedule a build (which would gate its deploy on a rebuild that never comes).
	resyncAll := func(now time.Time) {
		for _, a := range apps {
			anyBuild := false
			for j := range builds[a.Name] {
				if builds[a.Name][j].override == nil {
					builds[a.Name][j].dirty = true
					anyBuild = true
				}
			}
			if anyBuild {
				buildSched.MarkDirty(a.Name, now)
			}
			deploySched.MarkDirty(a.Name, now)
		}
	}

	rn := &runner{
		renderer: renderer,
		lookup:   render.NewVarLookup(opts.WorkDir),
		syncFn:   syncFn,
		report:   opts.Report,
		onError:  opts.OnError,
		onRender: opts.OnRender,
		log:      log,
	}

	buildResults := make(chan buildResult)
	deployResults := make(chan deployResult)
	referenced := make(map[string]map[string]bool)
	var wg sync.WaitGroup
	defer wg.Wait()

	// A kustomization can change its inputs, and .dockerignore can change which sources affect an image.
	refreshWatch := func() {
		mapping = watch.NewMapping(mappingEntries())
		if err := watcher.SetRoots(watchRoots()); err != nil {
			log.Error(err, "Re-deriving watch roots")
		}
	}

	gate := opts.Gate
	var gateDecisions <-chan Decision
	if gate != nil {
		gateDecisions = gate.Decisions
	}
	pendingBuilds := make(map[string]map[int]bool)
	pendingDeploy := make(map[string]bool)
	prompting := false
	abortPending := false
	dismissed := false
	var promptDeadline time.Time

	busy := false
	var busySince time.Time

	pendingEmpty := func() bool {
		for _, m := range pendingBuilds {
			if len(m) > 0 {
				return false
			}
		}
		return len(pendingDeploy) == 0
	}
	pendingItems := func() []PendingItem {
		var items []PendingItem
		for _, a := range apps {
			m := pendingBuilds[a.Name]
			for j := range a.Build {
				if m[j] {
					items = append(items, PendingItem{App: a.Name, Build: j, Label: a.Build[j].Name})
				}
			}
			if pendingDeploy[a.Name] && len(m) == 0 {
				items = append(items, PendingItem{App: a.Name, Build: DeployOnly, Label: a.Name})
			}
		}
		return items
	}
	gateIdle := func() bool { return buildSched.Idle() && deploySched.Idle() }
	maybePrompt := func(now time.Time) {
		if gate == nil || prompting || dismissed || pendingEmpty() || !gateIdle() || now.Before(promptDeadline) {
			return
		}
		items := pendingItems()
		if len(items) == 0 {
			return
		}
		prompting = true
		gate.Ask(items)
	}
	release := func(it PendingItem, now time.Time) {
		if it.Build == DeployOnly {
			delete(pendingDeploy, it.App)
			deploySched.MarkDirty(it.App, now)
			return
		}
		if m := pendingBuilds[it.App]; m != nil {
			delete(m, it.Build)
			if len(m) == 0 {
				delete(pendingBuilds, it.App)
			}
		}
		builds[it.App][it.Build].override = nil
		builds[it.App][it.Build].dirty = true
		buildSched.MarkDirty(it.App, now)
		deploySched.MarkDirty(it.App, now)
		delete(pendingDeploy, it.App)
	}

	for {
		now := time.Now()
		for _, name := range buildSched.StartDue(now) {
			app := byName[name]
			states := builds[name]
			// Snapshot dirty entries before starting the worker. Only the loop goroutine owns build state.
			var todo []int
			for j := range states {
				if states[j].dirty {
					todo = append(todo, j)
					states[j].dirty = false
				}
			}
			building[name] = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				built, err := BuildAll(ctx, app, todo, opts.Build, opts.MaxParallel)
				r := buildResult{app: name, built: built, ok: err == nil}
				if err != nil {
					r.failed = unbuilt(todo, built)
					opts.OnError(name, err)
				}
				select {
				case buildResults <- r:
				case <-ctx.Done():
				}
			}()
		}
		for _, name := range deploySched.StartDue(now) {
			app := byName[name]
			states := builds[name]
			needed := opts.NeededBuilds[name]
			// Snapshot image refs before starting the deploy worker. Build state belongs to the loop goroutine.
			images := make([]render.Image, 0, len(states)+len(needed))
			appendImage := func(image string, state buildState) {
				switch {
				case state.override != nil:
					images = append(images, *state.override)
				case state.tag != "":
					images = append(images, render.Image{Name: image, NewTag: state.tag})
				}
			}
			for j := range states {
				appendImage(app.Build[j].Image, states[j])
			}
			for _, ref := range needed {
				if ownerStates, selected := builds[ref.App]; selected {
					appendImage(ref.Image, ownerStates[ref.Index])
				} else if ov, ok := opts.Overrides[ref.Image]; ok {
					images = append(images, ov)
				}
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := rn.runDeploy(ctx, app, images, len(needed) > 0)
				select {
				case deployResults <- r:
				case <-ctx.Done():
				}
			}()
		}

		// Report the finished batch before asking about any remaining changes.
		if gateIdle() {
			if busy {
				busy = false
				if opts.OnIdle != nil {
					opts.OnIdle(now.Sub(busySince))
				}
			}
		} else if !busy {
			busy = true
			busySince = now
		}

		maybePrompt(now)
		if prompting && abortPending && !now.Before(promptDeadline) {
			abortPending = false
			if gate.Abort != nil {
				gate.Abort()
			}
		}

		var timerC <-chan time.Time
		var gateDeadline time.Time
		if gate != nil && !dismissed && !pendingEmpty() && gateIdle() {
			gateDeadline = promptWakeup(promptDeadline, prompting, abortPending)
		}
		deadline, ok := earliestDeadline(gateDeadline, buildSched, deploySched)
		if ok {
			timerC = time.After(time.Until(deadline))
		}

		select {
		case <-ctx.Done():
			return nil
		case <-opts.Resync:
			resyncAll(time.Now())
			log.Info("Manual resync requested", "apps", len(apps))
		case dec := <-gateDecisions:
			now := time.Now()
			prompting = false
			abortPending = false
			if dec.Reask {
				log.V(1).Info("build prompt re-asked with updated changes")
				break
			}
			if len(dec.Selected) == 0 {
				dismissed = true
				log.V(1).Info("build prompt skipped")
				break
			}
			for _, it := range dec.Selected {
				release(it, now)
			}
			promptDeadline = now
		case path, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			now := time.Now()
			changed := false
			for _, key := range mapping.AffectedBy(path) {
				name, entry, isBuild := parseKey(key)
				if gate != nil {
					if isBuild {
						log.V(1).Info("source change held for confirmation", "path", path, "app", name, "image", byName[name].Build[entry].Image)
						if pendingBuilds[name] == nil {
							pendingBuilds[name] = map[int]bool{}
						}
						pendingBuilds[name][entry] = true
					} else {
						log.V(1).Info("change held for confirmation", "path", path, "app", name)
						pendingDeploy[name] = true
					}
					changed = true
					continue
				}
				if isBuild {
					log.V(1).Info("source change detected", "path", path, "app", name, "image", byName[name].Build[entry].Image)
					builds[name][entry].override = nil
					builds[name][entry].dirty = true
					buildSched.MarkDirty(name, now)
				} else {
					log.V(1).Info("change detected", "path", path, "app", name)
				}
				deploySched.MarkDirty(name, now)
			}
			if changed {
				dismissed = false
				promptDeadline = now.Add(opts.Debounce)
				if prompting {
					abortPending = true
				}
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				// The producer returns after closing either channel. Reading a closed channel again would spin.
				return nil
			}
			// fsnotify can lose events on overflow, including source edits. Resync builds as well as deploys.
			log.Error(err, "watch error; some changes may have been missed — resyncing all apps")
			resyncAll(time.Now())
		case r := <-buildResults:
			now := time.Now()
			building[r.app] = false
			states := builds[r.app]
			for j, tag := range r.built {
				if states[j].tag == tag {
					continue
				}
				states[j].tag = tag
				image := byName[r.app].Build[j].Image
				for _, consumer := range consumers[image] {
					// An in-flight render can add an image missing from the previous render.
					if deploySched.Running(consumer) || referenced[consumer] == nil || referenced[consumer][image] {
						delete(pendingDeploy, consumer)
						deploySched.MarkDirty(consumer, now)
					}
				}
			}
			for _, j := range r.failed {
				states[j].dirty = true
			}
			buildSched.Finish(r.app, r.ok, now)
			if a, ok := byName[r.app]; ok {
				deriveScopes(a)
			}
			refreshWatch()
		case r := <-deployResults:
			if r.referenced != nil {
				referenced[r.app] = r.referenced
			}
			attempts, retryIn := deploySched.Finish(r.app, r.ok, time.Now())
			if !r.ok {
				// The whole app failed and the scheduler queued a retry: announce it
				// with the attempt number and backoff so a silent failure is visible,
				// keeping the error text on the line for grep-ability.
				log.Info(fmt.Sprintf("%s: sync failed (attempt %d); retrying in %s: %v", r.app, attempts, retryIn, r.err))
			}
			for i, a := range apps {
				if a.Name == r.app {
					rebuildRoots(i)
				}
			}
			refreshWatch()
		case <-timerC:
		}
	}
}

func promptWakeup(deadline time.Time, prompting, abortPending bool) time.Time {
	if !prompting || abortPending {
		return deadline
	}
	return time.Time{}
}

func earliestDeadline(earliest time.Time, scheds ...*schedule.Scheduler) (time.Time, bool) {
	found := !earliest.IsZero()
	for _, s := range scheds {
		if d, ok := s.NextDeadline(); ok && (!found || d.Before(earliest)) {
			earliest = d
			found = true
		}
	}
	return earliest, found
}

type buildResult struct {
	app    string
	ok     bool
	built  map[int]string
	failed []int
}

type deployResult struct {
	app        string
	ok         bool
	err        error
	referenced map[string]bool
}

func unbuilt(todo []int, built map[int]string) []int {
	var failed []int
	for _, j := range todo {
		if _, ok := built[j]; !ok {
			failed = append(failed, j)
		}
	}
	return failed
}

type runner struct {
	renderer *render.Renderer
	lookup   func(string) (string, bool)
	syncFn   SyncFunc
	report   func(app string, stats SyncStats, took time.Duration)
	onError  func(app string, err error)
	onRender func(app string, referenced map[string]bool)
	log      logr.Logger
}

func (rn *runner) runDeploy(ctx context.Context, app config.App, images []render.Image, trackImages bool) deployResult {
	started := time.Now()
	result := deployResult{app: app.Name}
	var observe func(string, map[string]bool)
	if trackImages {
		observe = func(name string, repos map[string]bool) {
			result.referenced = repos
			if rn.onRender != nil {
				rn.onRender(name, repos)
			}
		}
	}
	res, err := rn.renderer.PrepareDeploy(app, rn.lookup, images, observe)
	if err != nil {
		rn.onError(app.Name, err)
		result.err = err
		return result
	}
	stats, err := rn.syncFn(ctx, app.Name, res.Objects)
	if err != nil {
		rn.onError(app.Name, err)
		result.err = err
		return result
	}
	rn.reportSync(app.Name, stats, time.Since(started))
	result.ok = true
	return result
}

func (rn *runner) reportSync(app string, stats SyncStats, took time.Duration) {
	if rn.report != nil {
		rn.report(app, stats, took)
		return
	}
	kv := []any{"app", app, "applied", stats.Applied}
	if stats.Pruned > 0 {
		kv = append(kv, "pruned", stats.Pruned)
	}
	if stats.Failed > 0 {
		kv = append(kv, "failed", stats.Failed)
	}
	if stats.Degraded > 0 {
		kv = append(kv, "degraded", stats.Degraded)
	}
	kv = append(kv, "took", ui.Duration(took))
	rn.log.Info("Synced", kv...)
}

// BuildAll runs up to maxParallel dirty batches at once (no cap if nonpositive).
// On the first failure it cancels the rest and returns completed tags with the error.
func BuildAll(ctx context.Context, app config.App, todo []int, buildFn BuildFunc, maxParallel int) (map[int]string, error) {
	batches := app.BuildBatches(todo)
	built := make(map[int]string, len(todo))
	if len(batches) == 0 {
		return built, nil
	}
	var sem chan struct{}
	if maxParallel > 0 {
		sem = make(chan struct{}, maxParallel)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once
	for _, batch := range batches {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if sem != nil {
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				defer func() { <-sem }()
			}
			builds := make([]config.Build, len(batch))
			for k, j := range batch {
				builds[k] = app.Build[j]
			}
			refs, err := buildFn(ctx, app.Name, builds)
			if err != nil {
				errOnce.Do(func() { firstErr = err; cancel() })
				return
			}
			mu.Lock()
			for k, j := range batch {
				built[j] = build.Tag(refs[k])
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	return built, firstErr
}

// NUL separates the index from the app name because Kubernetes label values cannot contain it.
const keySep = "\x00"

func buildKey(app string, entry int) string {
	return app + keySep + strconv.Itoa(entry)
}

func parseKey(key string) (app string, entry int, isBuild bool) {
	app, num, found := strings.Cut(key, keySep)
	if !found {
		return key, 0, false
	}
	entry, _ = strconv.Atoi(num)
	return app, entry, true
}
