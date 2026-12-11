package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/engine"
	"github.com/motoki317/ksync/internal/ui"
)

func destroyOrder(apps []config.App) []config.App {
	apps = config.SortByNeeds(apps)
	slices.Reverse(apps)
	return apps
}

func runDestroy(path, kctx *string, yes *bool, timeout *time.Duration, names, profiles []string) error {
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
	if !*yes {
		return fmt.Errorf("destroy deletes every tracked resource of: %s on context %s — re-run with --yes to confirm", strings.Join(appNames(apps), ", "), kubeContext)
	}
	fmt.Fprintf(os.Stderr, "destroying %d app(s) on context %s: %s\n", len(apps), kubeContext, strings.Join(appNames(apps), ", "))

	ctx, stop := signalContext()
	defer stop()

	_, engineLog := setupLogging(false)
	eng, err := engine.New(kubeContext, engineLog)
	if err != nil {
		return err
	}
	defer eng.Close()

	out := ui.NewColors(os.Stderr)
	nameW := nameColWidth(apps)
	return destroyApps(ctx, apps, *timeout,
		func(ctx context.Context, app string, opts engine.SyncOptions) (engine.Outcome, error) {
			return eng.Sync(ctx, app, nil, opts)
		},
		func(app string, results engine.Outcome, took time.Duration) {
			printSummary(os.Stderr, out, app, results, nil, took, nameW)
		})
}

// destroySyncFunc is the slice of engine.Sync that destroyApps needs — narrowed
// so the destroy flow is testable without a live cluster.
type destroySyncFunc func(ctx context.Context, app string, opts engine.SyncOptions) (engine.Outcome, error)

// AllowEmpty permits the intentional empty target; FailFast reports a denied delete without retrying.
func destroyApps(ctx context.Context, apps []config.App, timeout time.Duration, sync destroySyncFunc, report func(app string, results engine.Outcome, took time.Duration)) error {
	for _, app := range destroyOrder(apps) {
		syncCtx, cancel := withTimeout(ctx, timeout)
		start := time.Now()
		results, err := sync(syncCtx, app.Name, engine.SyncOptions{Prune: true, AllowEmpty: true, FailFast: true})
		cancel()
		if err != nil {
			return fmt.Errorf("app %s: destroy: %w", app.Name, err)
		}
		report(app.Name, results, time.Since(start))
	}
	return nil
}
