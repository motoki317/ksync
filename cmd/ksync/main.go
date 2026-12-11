package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"

	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/engine"
	"github.com/motoki317/ksync/internal/loop"
	"github.com/motoki317/ksync/internal/render"
	"github.com/motoki317/ksync/internal/ui"
)

// Without a deadline, gitops-engine can wait indefinitely for an unhealthy wave.
const defaultSyncTimeout = 5 * time.Minute

// Registering signals disables default termination. A second signal must still exit while
// a render or cache call ignores cancellation.
func signalContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		fmt.Fprintln(os.Stderr, "\ninterrupt received; press Ctrl-C again to force quit")
		cancel()
		<-sig
		os.Exit(130)
	}()
	return ctx, cancel
}

// Release builds set this with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	root := newRootCmd()
	err := root.Execute()
	if msg, code := exitStatus(err, root); code != 0 {
		fmt.Fprintln(os.Stderr, msg)
		os.Exit(code)
	}
}

func exitStatus(err error, root *cobra.Command) (msg string, code int) {
	switch {
	case err == nil:
		return "", 0
	case errors.Is(err, context.Canceled):
		// Shells use status 130 for an interrupt.
		return "ksync: interrupted", 130
	default:
		m := err.Error()
		// Cobra has no typed unknown-command error. Match the root path so extra
		// arguments to a valid command do not get the unknown-command hint.
		if strings.HasPrefix(m, "unknown command ") && strings.HasSuffix(m, `for "`+root.CommandPath()+`"`) {
			m += "\nrun 'ksync help' for the command list"
		}
		return "ksync: " + m, 1
	}
}

func resolveContext(cfg *config.Config, override string) (string, error) {
	kubeContext, err := cfg.SelectContext(override)
	if err != nil {
		return "", err
	}
	if cfg.MatchedViaGlob(kubeContext) {
		fmt.Fprintf(os.Stderr, "ksync: context %q matched a glob in allowedContexts\n", kubeContext)
	}
	return kubeContext, nil
}

func renderContext(cfg *config.Config, override string, offline bool) (string, error) {
	if offline {
		return "", nil
	}
	return resolveContext(cfg, override)
}

func runRender(path, kctx *string, offline *bool, maxParallel *int, names, profiles []string) error {
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	apps, err := cfg.Select(names, profiles)
	if err != nil {
		return err
	}
	kubeContext, err := renderContext(cfg, *kctx, *offline)
	if err != nil {
		return err
	}
	renderOpts, cleanup, err := renderOptions(kubeContext, *offline)
	if err != nil {
		return err
	}
	defer cleanup()
	r := render.New(renderOpts)
	lookup := render.NewVarLookup(cfg.Dir())
	yamls, err := renderConcurrently(apps, *maxParallel, func(app config.App) ([]byte, error) {
		res, err := r.RenderApp(app, lookup)
		if err != nil {
			return nil, fmt.Errorf("app %s: %w", app.Name, err)
		}
		yml, err := res.YAML()
		if err != nil {
			return nil, fmt.Errorf("app %s: %w", app.Name, err)
		}
		return yml, nil
	})
	if err != nil {
		return err
	}
	for i, yml := range yamls {
		if i > 0 {
			fmt.Println("---")
		}
		if _, err := os.Stdout.Write(yml); err != nil {
			return err
		}
	}
	return nil
}

// Callbacks can run concurrently. Store results by index to preserve app order.
func renderConcurrently[T any](apps []config.App, maxParallel int, fn func(config.App) (T, error)) ([]T, error) {
	out := make([]T, len(apps))
	errs := make([]error, len(apps))
	if maxParallel <= 0 || maxParallel > len(apps) {
		maxParallel = len(apps)
	}
	if maxParallel < 1 {
		maxParallel = 1
	}
	sem := make(chan struct{}, maxParallel)
	var wg sync.WaitGroup
	for i := range apps {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			v, err := fn(apps[i])
			if err != nil {
				errs[i] = err
				return
			}
			out[i] = v
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

func setupLogging(verbose bool) (app, engineLog logr.Logger) {
	v := 0
	if verbose {
		v = 1
	}
	app = ui.New(ui.Options{Writer: os.Stderr, Verbosity: v})
	// Route both klog and gitops-engine through the quiet logger: their routine messages use Info.
	engineLog = ui.New(ui.Options{Writer: os.Stderr, Quiet: true})
	klog.SetLogger(engineLog)
	return app, engineLog
}

func runSync(path, kctx *string, prune, force, verbose, offline, clientDiff *bool, timeout *time.Duration, maxParallel *int, images stringSlice, names, profiles []string) error {
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	apps, err := cfg.Select(names, profiles)
	if err != nil {
		return err
	}
	apps = config.SortByNeeds(apps)
	if note := excludedNeedsNote(apps, names); note != "" {
		fmt.Fprintln(os.Stderr, note)
	}
	kubeContext, err := resolveContext(cfg, *kctx)
	if err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	appLog, engineLog := setupLogging(*verbose)
	overrides, err := imageOverrides(cfg, images, appLog)
	if err != nil {
		return err
	}
	eng, err := engine.New(kubeContext, engineLog)
	if err != nil {
		return err
	}
	defer eng.Close()

	if err := addNeededLiveTags(cfg, apps, overrides, eng.LiveObjects); err != nil {
		return err
	}
	onRender := neededImageNotes(cfg, apps, overrides, os.Stderr)

	out := ui.NewColors(os.Stderr)
	renderOpts, cleanup, err := renderOptions(kubeContext, *offline)
	if err != nil {
		return err
	}
	defer cleanup()
	r := render.New(renderOpts)
	lookup := render.NewVarLookup(cfg.Dir())
	prog := newProgress(os.Stderr, out, apps)
	buildFn := makeBuildFunc(ctx, cfg, prog, kubeContext)
	multi := len(apps) > 1
	nameW := nameColWidth(apps)
	if multi {
		printPlan(os.Stderr, out, apps, kubeContext)
	}
	var mu sync.Mutex
	var agg loop.SyncStats
	var synced int
	var degradedApps []string
	started := time.Now()
	var footer *ui.Footer
	if multi {
		// The ticker reads the tally under the same lock as the app workers.
		footer = ui.StartFooter(os.Stderr, out, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return summaryLines(out, len(apps), synced, agg, degradedApps, time.Since(started), false)
		})
	}
	// Builds run ahead of the needs DAG: an image is local, so it can build
	// while the apps it depends on still deploy. The deploy phase below awaits
	// each app's own build, so nothing applies an unbuilt image — but no build
	// waits behind a deploy, so a one-time sync is never slower than the loop's
	// startup pass (which does the same; ADR 20260616-eager-build-ahead).
	buildCtx, buildCancel := context.WithCancel(ctx)
	awaitBuild, waitBuilds := startEagerBuilds(buildCtx, apps, buildFn, *maxParallel, overrides)
	defer waitBuilds()
	defer buildCancel()
	// signalCtx is the SIGINT/SIGTERM context; runByNeeds derives a child it cancels
	// on the first app error. Inside the closure, ctx is that derived child (cancelled
	// by both a user Ctrl-C and a sibling-abort), so the diagnostic gate reads the
	// signal context directly to tell a real interrupt from a sibling-abort.
	signalCtx := ctx
	userInterrupted := func() bool { return signalCtx.Err() != nil }
	err = runByNeeds(ctx, apps, *maxParallel, func(ctx context.Context, app config.App) error {
		bo := awaitBuild(app.Name)
		if bo.err != nil {
			prog.finish(app.Name, nil)
			return fmt.Errorf("app %s: build failed: %w", app.Name, bo.err)
		}
		needed := cfg.NeededBuilds(app)
		neededTags := make(map[string]map[int]string)
		for _, ref := range needed {
			if _, ok := neededTags[ref.App]; !ok {
				neededTags[ref.App] = awaitBuild(ref.App).tags
			}
		}
		appImages := syncImages(app, bo.tags, needed, neededTags, overrides)
		var appOnRender func(string, map[string]bool)
		if len(needed) > 0 {
			appOnRender = onRender
		}
		results, degraded, err := deployApp(ctx, r, eng, prog, app, appImages, lookup, appOnRender, *prune, *force, !*clientDiff, *timeout, userInterrupted)
		if err != nil {
			prog.finish(app.Name, nil)
			return err
		}
		stats := syncStats(results)
		stats.Degraded = len(degraded)
		mu.Lock()
		synced++
		agg.Add(stats)
		if stats.Degraded > 0 {
			degradedApps = append(degradedApps, app.Name)
		}
		mu.Unlock()
		// Tally first: Finish repaints the footer and must run outside the tally lock.
		summary, symbol := applyParts(out, stats)
		summary = withRetryCount(summary, prog.retriesFor(app.Name))
		prog.finish(app.Name, &ui.CommitInfo{Summary: summary, Symbol: symbol, Above: failureLines(out, results, degraded), NameW: nameW})
		return nil
	})
	// Stop and drain any eager builds still running — a failed or aborted run
	// leaves some unfinished — before the Summary, so a late build's failure line
	// cannot land after it. waitBuilds is wg.Wait, safe to call here and again via
	// the defer.
	buildCancel()
	waitBuilds()
	footer.Stop()
	if multi {
		mu.Lock()
		final := summaryLines(out, len(apps), synced, agg, degradedApps, time.Since(started), true)
		mu.Unlock()
		printSummaryBlock(os.Stderr, final)
		printTimings(os.Stderr, out, prog.takeTimings())
	}
	return err
}

func syncImages(app config.App, tags map[int]string, needed []config.BuildRef, neededTags map[string]map[int]string, overrides map[string]render.Image) []render.Image {
	images := make([]render.Image, 0, len(app.Build)+len(needed))
	appendImage := func(image string, tags map[int]string, index int) {
		if ov, ok := overrides[image]; ok {
			images = append(images, ov)
		} else if tag, ok := tags[index]; ok {
			images = append(images, render.Image{Name: image, NewTag: tag})
		}
	}
	for j, b := range app.Build {
		appendImage(b.Image, tags, j)
	}
	for _, ref := range needed {
		appendImage(ref.Image, neededTags[ref.App], ref.Index)
	}
	return images
}

// The deploy row lands in the app's pipeline. The caller commits it after tallying,
// so the live footer's count tracks the committed lines.
func deployApp(ctx context.Context, r *render.Renderer, eng *engine.Engine, prog *progress, app config.App, images []render.Image, lookup func(string) (string, bool), onRender func(string, map[string]bool), prune, force, serverSide bool, timeout time.Duration, userInterrupted func() bool) (engine.Outcome, []string, error) {
	res, err := r.PrepareDeploy(app, lookup, images, onRender)
	if err != nil {
		return engine.Outcome{}, nil, fmt.Errorf("app %s: %w", app.Name, err)
	}
	deploy := prog.pipeline(app.Name).Deploy()
	deploy.Start()
	syncCtx, cancel := withTimeout(ctx, timeout)
	defer cancel()
	results, err := eng.Sync(syncCtx, app.Name, res.Objects, engine.SyncOptions{Prune: prune, Force: force, Namespace: app.Namespace, ServerSide: serverSide, OnWait: deployWait(deploy), OnRetry: deployRetry(deploy, prog.colors, app.Name, prog)})
	deploy.Done(err)
	if err != nil {
		reportSyncDiagnostics(eng, prog.w, prog.colors, app.Name, app.Namespace, res.Objects, err, userInterrupted())
		return engine.Outcome{}, nil, fmt.Errorf("app %s: %w", app.Name, err)
	}
	return results, eng.AppDegraded(app.Name, app.Namespace, res.Objects), nil
}

func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func runWatch(path, kctx *string, prune, auto, verbose, offline, clientDiff *bool, debounce, timeout *time.Duration, maxParallel *int, images stringSlice, names, profiles []string) error {
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	apps, err := cfg.Select(names, profiles)
	if err != nil {
		return err
	}
	kubeContext, err := resolveContext(cfg, *kctx)
	if err != nil {
		return err
	}

	ctx, cancel := signalContext()
	defer cancel()

	log, engineLog := setupLogging(*verbose)
	overrides, err := imageOverrides(cfg, images, log)
	if err != nil {
		return err
	}
	renderOpts, cleanup, err := renderOptions(kubeContext, *offline)
	if err != nil {
		return err
	}
	defer cleanup()
	eng, err := engine.New(kubeContext, engineLog)
	if err != nil {
		return err
	}
	defer eng.Close()

	if err := addNeededLiveTags(cfg, apps, overrides, eng.LiveObjects); err != nil {
		return err
	}

	out := ui.NewColors(os.Stderr)
	nsByApp := make(map[string]string, len(apps))
	for _, a := range apps {
		nsByApp[a.Name] = a.Namespace
	}
	prog := newProgress(os.Stderr, out, apps)
	syncFn := func(parent context.Context, app string, objs []*unstructured.Unstructured) (loop.SyncStats, error) {
		ctx, cancel := withTimeout(parent, *timeout)
		defer cancel()
		deploy := prog.pipeline(app).Deploy()
		deploy.Start()
		results, err := eng.Sync(ctx, app, objs, engine.SyncOptions{Prune: *prune, Namespace: nsByApp[app], ServerSide: !*clientDiff, OnWait: deployWait(deploy), OnRetry: deployRetry(deploy, out, app, prog)})
		deploy.Done(err)
		stats := syncStats(results)
		if err == nil {
			stats.Degraded = len(eng.AppDegraded(app, nsByApp[app], objs))
		} else {
			reportSyncDiagnostics(eng, os.Stderr, out, app, nsByApp[app], objs, err, false)
		}
		return stats, err
	}
	var gate *loop.Gate
	if !*auto && interactiveTerminal() {
		gate = newBuildGate(ctx, cancel, os.Stderr, out)
		log.Info("Watching; on change you'll be asked what to rebuild — Ctrl-C to quit")
	} else {
		log.Info("Watching; rebuilding automatically on change — Ctrl-C to quit")
	}

	reporter := startWatchReporter(os.Stderr, out, log, prog, apps, kubeContext)
	defer reporter.stop()
	neededBuilds := make(map[string][]config.BuildRef)
	for _, app := range apps {
		if refs := cfg.NeededBuilds(app); len(refs) > 0 {
			neededBuilds[app.Name] = refs
		}
	}
	return loop.Run(ctx, apps, syncFn, loop.Options{
		Debounce:     *debounce,
		MaxParallel:  *maxParallel,
		Render:       renderOpts,
		WorkDir:      cfg.Dir(),
		Build:        makeBuildFunc(ctx, cfg, prog, kubeContext),
		Overrides:    overrides,
		NeededBuilds: neededBuilds,
		OnRender:     neededImageNotes(cfg, apps, overrides, os.Stderr),
		Log:          log,
		Report:       reporter.report,
		OnError:      func(app string, _ error) { prog.finish(app, nil) },
		Gate:         gate,
		OnIdle:       reporter.onIdle,
	})
}
