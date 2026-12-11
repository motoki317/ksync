package main

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/engine"
	"github.com/motoki317/ksync/internal/loop"
	"github.com/motoki317/ksync/internal/ui"
)

func excludedNeedsNote(selected []config.App, names []string) string {
	if len(names) == 0 {
		return ""
	}
	in := make(map[string]bool, len(selected))
	for _, a := range selected {
		in[a.Name] = true
	}
	var missing []string
	seen := map[string]bool{}
	for _, a := range selected {
		for _, dep := range a.Needs {
			if !in[dep] && !seen[dep] {
				seen[dep] = true
				missing = append(missing, dep)
			}
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("note: not syncing dependencies %s (not selected); assuming they are already deployed", strings.Join(missing, ", "))
}

func appNames(apps []config.App) []string {
	names := make([]string, len(apps))
	for i, a := range apps {
		names[i] = a.Name
	}
	return names
}

func syncStats(result engine.Outcome) loop.SyncStats {
	return loop.SyncStats{Applied: result.Applied, Pruned: result.Pruned, Failed: len(result.Failures)}
}

// summaryBlock renders one app's committed sync block: the ship-emoji apply
// line, preceded by a line per failed resource (✗) and per degraded one (⚠). It
// is what destroy prints directly (a synced app commits the richer pipeline
// block via ui.CommitInfo instead).
func summaryBlock(c ui.Colors, app string, results engine.Outcome, degraded []string, took time.Duration, nameW int) string {
	var b strings.Builder
	s := syncStats(results)
	s.Degraded = len(degraded)
	for _, line := range failureLines(c, results, degraded) {
		b.WriteString(line + "\n")
	}
	fmt.Fprintf(&b, "%s\n", appSyncLine(c, app, s, took, nameW))
	return b.String()
}

// failureLines lists the per-resource notices that print above an app's committed
// block: a ✗ for each resource the sync failed on, and a ⚠ for each that applied
// cleanly but is broken at runtime (CrashLoop, failed Job) — a sync success the
// developer still needs to see. Empty on a clean sync (the common case).
func failureLines(c ui.Colors, results engine.Outcome, degraded []string) []string {
	var lines []string
	for _, failure := range results.Failures {
		lines = append(lines, fmt.Sprintf("  %s %s: %s", c.Red("✗"), failure.Key, failure.Message))
	}
	for _, line := range degraded {
		lines = append(lines, fmt.Sprintf("  %s %s", c.Yellow("⚠"), c.Dim(line)))
	}
	return lines
}

// printSummary writes one app's summary block above any live block (destroy has
// no pipeline of its own to commit).
func printSummary(w io.Writer, c ui.Colors, app string, results engine.Outcome, degraded []string, took time.Duration, nameW int) {
	ui.WriteLine(ui.SectionPipeline, w, summaryBlock(c, app, results, degraded, took, nameW))
}

func applyParts(c ui.Colors, s loop.SyncStats) (summary, symbol string) {
	parts := []string{fmt.Sprintf("%d applied", s.Applied)}
	if s.Pruned > 0 {
		parts = append(parts, fmt.Sprintf("%d pruned", s.Pruned))
	}
	if s.Failed > 0 {
		parts = append(parts, c.Red(fmt.Sprintf("%d failed", s.Failed)))
	}
	if s.Degraded > 0 {
		parts = append(parts, c.Yellow(fmt.Sprintf("%d degraded", s.Degraded)))
	}
	symbol = c.Green("✓")
	if s.Degraded > 0 {
		symbol = c.Yellow("⚠")
	}
	if s.Failed > 0 {
		symbol = c.Red("✗")
	}
	return c.Dim(strings.Join(parts, ", ")), symbol
}

func appSyncLine(c ui.Colors, app string, s loop.SyncStats, took time.Duration, nameW int) string {
	summary, symbol := applyParts(c, s)
	return ui.DeployLine(c, app, "", summary, symbol, took, nameW)
}

func nameColWidth(apps []config.App) int {
	if len(apps) <= 1 {
		return 0
	}
	w := 0
	for _, a := range apps {
		if len(a.Name) > w {
			w = len(a.Name)
		}
	}
	return w
}

func printPlan(w io.Writer, c ui.Colors, apps []config.App, kubeContext string) {
	names := appNames(apps)
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", c.Bold("Plan"))
	fmt.Fprintf(&b, "  %s %s %s\n", fmt.Sprintf("%d apps", len(apps)), c.Dim("→"), c.Bold(kubeContext))
	fmt.Fprintf(&b, "  %s\n", c.Dim(strings.Join(names, " ")))
	ui.WriteLine(ui.SectionPlan, w, b.String())
}

func summaryLines(c ui.Colors, total, synced int, agg loop.SyncStats, degradedApps []string, elapsed time.Duration, final bool) []string {
	type row struct{ label, value string }
	appsVal := fmt.Sprintf("%d/%d synced", synced, total)
	if final {
		appsVal = fmt.Sprintf("%d synced", synced)
	}
	rows := []row{{"Apps", c.Bold(appsVal)}}
	if agg.Failed > 0 {
		rows = append(rows, row{"Failed", c.Red(fmt.Sprintf("%d failed", agg.Failed))})
	}
	if agg.Degraded > 0 {
		v := c.Yellow(fmt.Sprintf("%d degraded", agg.Degraded))
		// A long list of names can wrap and break the pinned footer.
		if final && len(degradedApps) > 0 {
			v += c.Dim("  " + strings.Join(degradedApps, ", "))
		}
		rows = append(rows, row{"Degraded", v})
	}
	rows = append(rows, row{"Duration", ui.Duration(elapsed)})

	width := 0
	for _, ln := range rows {
		if len(ln.label) > width {
			width = len(ln.label)
		}
	}
	lines := []string{c.Bold("Summary")}
	for _, ln := range rows {
		// Pad before adding color: ANSI escapes have no display width.
		lines = append(lines, fmt.Sprintf("  %s  %s", c.Dim(fmt.Sprintf("%*s", width, ln.label)), ln.value))
	}
	return lines
}

func printSummaryBlock(w io.Writer, lines []string) {
	ui.WriteLine(ui.SectionSummary, w, strings.Join(lines, "\n")+"\n")
}

func printTimings(w io.Writer, c ui.Colors, entries []timingEntry) {
	if len(entries) == 0 {
		return
	}
	var b strings.Builder
	b.WriteString(c.Bold("Timings") + "\n")
	for _, e := range entries {
		b.WriteString("  " + e.line + "\n")
	}
	ui.WriteLine(ui.SectionTimings, w, b.String())
}
