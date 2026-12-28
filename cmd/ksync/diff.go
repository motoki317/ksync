package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/pmezard/go-difflib/difflib"

	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/engine"
	"github.com/motoki317/ksync/internal/render"
	"github.com/motoki317/ksync/internal/ui"
)

type appDiff struct {
	app      config.App
	diffs    []engine.ResourceDiff
	carried  []string
	atSrcRef []string
}

func runDiff(ctx context.Context, path, kctx *string, prune, offline, clientDiff *bool, maxParallel *int, images stringSlice, names, profiles []string) error {
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	apps, err := cfg.Select(names, profiles)
	if err != nil {
		return err
	}
	apps = config.SortByNeeds(apps)
	kubeContext, err := resolveContext(cfg, *kctx)
	if err != nil {
		return err
	}

	appLog, engineLog := setupLogging(false)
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

	renderOpts, cleanup, err := renderOptions(kubeContext, *offline)
	if err != nil {
		return err
	}
	defer cleanup()
	r := render.New(renderOpts)
	lookup := render.NewVarLookup(cfg.Dir())
	selected := make(map[string]bool, len(apps))
	neededOwners := make(map[string]bool)
	for _, app := range apps {
		selected[app.Name] = true
		for _, ref := range cfg.NeededBuilds(app) {
			if _, supplied := overrides[ref.Image]; !supplied {
				neededOwners[ref.App] = true
			}
		}
	}
	ownerTags := make(map[string]map[string]string)
	for _, app := range apps {
		if neededOwners[app.Name] {
			tags, err := liveBuildTags(app, eng.LiveObjects)
			if err != nil {
				return fmt.Errorf("live tags for app %s: %w", app.Name, err)
			}
			ownerTags[app.Name] = tags
		}
	}

	results, err := renderConcurrently(apps, *maxParallel, func(app config.App) (appDiff, error) {
		return diffApp(ctx, r, eng, lookup, app, cfg.NeededBuilds(app), selected, overrides, ownerTags, onRender, *prune, !*clientDiff)
	})
	if err != nil {
		return err
	}

	out := ui.NewColors(os.Stdout)
	if _, err := fmt.Fprint(os.Stdout, formatDiff(out, results)); err != nil {
		return err
	}
	return nil
}

// Diff does not build images. Carry forward live dev tags to avoid per-build noise.
func diffApp(ctx context.Context, r *render.Renderer, eng *engine.Engine, lookup func(string) (string, bool), app config.App, needed []config.BuildRef, selected map[string]bool, overrides map[string]render.Image, ownerTags map[string]map[string]string, onRender func(string, map[string]bool), prune, serverSide bool) (appDiff, error) {
	res, err := r.RenderApp(app, lookup)
	if err != nil {
		return appDiff{}, fmt.Errorf("app %s: %w", app.Name, err)
	}
	// Unreferenced builds must not produce carry-forward notes. Read the
	// manifest repos before overrides can rename them.
	referenced := res.ReferencedRepos()
	if onRender != nil {
		onRender(app.Name, referenced)
	}
	supplied, buildRepos, carried := diffImages(app, needed, selected, referenced, overrides, ownerTags)
	if len(supplied) > 0 {
		if err := res.SetImages(supplied); err != nil {
			return appDiff{}, fmt.Errorf("app %s: %w", app.Name, err)
		}
	}
	if len(buildRepos) > 0 {
		live, err := eng.LiveObjects(app.Name, app.Namespace, res.Objects)
		if err != nil {
			return appDiff{}, fmt.Errorf("app %s: %w", app.Name, err)
		}
		consumerCarried, err := res.CarryForwardBuildTags(live, buildRepos)
		if err != nil {
			return appDiff{}, fmt.Errorf("app %s: %w", app.Name, err)
		}
		carried = append(carried, consumerCarried...)
	}
	diffs, err := eng.Diff(ctx, app.Name, res.Objects, engine.DiffOptions{Prune: prune, Namespace: app.Namespace, ServerSide: serverSide})
	if err != nil {
		return appDiff{}, fmt.Errorf("app %s: %w", app.Name, err)
	}
	return appDiff{app: app, diffs: diffs, carried: carried, atSrcRef: subtract(buildRepos, carried)}, nil
}

func diffImages(app config.App, needed []config.BuildRef, selected, deployed map[string]bool, overrides map[string]render.Image, ownerTags map[string]map[string]string) (supplied []render.Image, buildRepos, carried []string) {
	classify := func(image string, syncBuildsImage bool, ownerTag string) {
		if ov, ok := overrides[image]; ok {
			supplied = append(supplied, ov)
		} else if syncBuildsImage && deployed[image] {
			if ownerTag != "" {
				supplied = append(supplied, render.Image{Name: image, NewTag: ownerTag})
				carried = append(carried, image)
			} else {
				buildRepos = append(buildRepos, image)
			}
		}
	}
	for _, b := range app.Build {
		classify(b.Image, true, "")
	}
	for _, ref := range needed {
		classify(ref.Image, selected[ref.App], ownerTags[ref.App][ref.Image])
	}
	return supplied, buildRepos, carried
}

func subtract(all, remove []string) []string {
	if len(remove) == 0 {
		return all
	}
	gone := make(map[string]struct{}, len(remove))
	for _, r := range remove {
		gone[r] = struct{}{}
	}
	var out []string
	for _, a := range all {
		if _, ok := gone[a]; !ok {
			out = append(out, a)
		}
	}
	return out
}

func formatDiff(c ui.Colors, results []appDiff) string {
	var b strings.Builder
	var inSync []string
	var creates, updates, prunes, sections int
	for _, ad := range results {
		if len(ad.diffs) == 0 && len(ad.atSrcRef) == 0 {
			inSync = append(inSync, ad.app.Name)
			continue
		}
		sections++
		fmt.Fprintf(&b, "%s\n", c.Bold(ad.app.Name))
		for _, d := range ad.diffs {
			switch d.Type {
			case engine.DiffCreate:
				creates++
			case engine.DiffPrune:
				prunes++
			default:
				updates++
			}
			b.WriteString(resourceDiffBlock(c, d))
		}
		if len(ad.carried) > 0 {
			fmt.Fprintf(&b, "  %s\n", c.Dim("note: carried forward live dev tag for "+strings.Join(ad.carried, ", ")+" (not rebuilt)"))
		}
		if len(ad.atSrcRef) > 0 {
			fmt.Fprintf(&b, "  %s\n", c.Dim("note: "+strings.Join(ad.atSrcRef, ", ")+" shown at source ref; sync rebuilds to a fresh dev tag"))
		}
		b.WriteByte('\n')
	}
	if sections == 0 {
		return c.Dim("No changes; the cluster matches the rendered apps.") + "\n"
	}
	if len(inSync) > 0 {
		fmt.Fprintf(&b, "%s\n\n", c.Dim("In sync: "+strings.Join(inSync, ", ")))
	}
	b.WriteString(diffSummaryLine(c, creates, updates, prunes))
	return b.String()
}

func resourceDiffBlock(c ui.Colors, d engine.ResourceDiff) string {
	var sym, verb func(string) string
	var mark string
	switch d.Type {
	case engine.DiffCreate:
		mark, sym, verb = "+", c.Green, c.Green
	case engine.DiffPrune:
		mark, sym, verb = "-", c.Red, c.Red
	default:
		mark, sym, verb = "~", c.Yellow, c.Yellow
	}
	name := d.Kind + "/" + d.Name
	header := fmt.Sprintf("  %s %s", sym(mark), c.Bold(name))
	if d.Namespace != "" {
		header += "  " + c.Dim(d.Namespace)
	}
	header += "  " + verb(d.Type.String())
	body := colorizeDiff(c, unifiedDiff(d.Before, d.After))
	return header + "\n" + body
}

func unifiedDiff(before, after string) string {
	s, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:       splitDiffLines(before),
		B:       splitDiffLines(after),
		Context: 3,
	})
	if err != nil {
		// Keep the resource header even if difflib reports a writer error.
		return fmt.Sprintf("    (diff render failed: %v)\n", err)
	}
	return s
}

// difflib.SplitLines adds a phantom line for an empty side.
func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	return difflib.SplitLines(s)
}

func colorizeDiff(c ui.Colors, diff string) string {
	if diff == "" {
		return ""
	}
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(diff, "\n"), "\n") {
		var colored string
		switch {
		case strings.HasPrefix(line, "+"):
			colored = c.Green(line)
		case strings.HasPrefix(line, "-"):
			colored = c.Red(line)
		case strings.HasPrefix(line, "@@"):
			colored = c.Cyan(line)
		default:
			colored = c.Dim(line)
		}
		b.WriteString("    " + colored + "\n")
	}
	return b.String()
}

func diffSummaryLine(c ui.Colors, creates, updates, prunes int) string {
	parts := []string{
		fmt.Sprintf("%d to create", creates),
		fmt.Sprintf("%d to update", updates),
		fmt.Sprintf("%d to prune", prunes),
	}
	return c.Bold("Summary") + "  " + c.Dim(strings.Join(parts, ", ")) + "\n"
}
