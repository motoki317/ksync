package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/term"

	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/loop"
	"github.com/motoki317/ksync/internal/ui"
)

// The picker reads raw keys from stdin and draws on stderr. Both must be terminals.
func interactiveTerminal() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd()))
}

// The loop opens one prompt at a time. The picker handles Ctrl-C itself
// because the terminal sends no SIGINT in raw mode.
type buildGate struct {
	ctx       context.Context
	cancel    context.CancelFunc
	w         io.Writer
	out       ui.Colors
	decisions chan loop.Decision

	mu    sync.Mutex
	abort chan struct{}
}

func newBuildGate(ctx context.Context, cancel context.CancelFunc, w io.Writer, out ui.Colors) *loop.Gate {
	g := &buildGate{ctx: ctx, cancel: cancel, w: w, out: out, decisions: make(chan loop.Decision)}
	return &loop.Gate{Ask: g.ask, Abort: g.abortPrompt, Decisions: g.decisions}
}

func (g *buildGate) ask(pending []loop.PendingItem) {
	items := make([]ui.PromptItem, len(pending))
	for i, p := range pending {
		if p.Build == loop.DeployOnly {
			items[i] = ui.PromptItem{Icon: ui.IconDeploy, Label: p.Label, Note: "manifests only"}
		} else {
			items[i] = ui.PromptItem{Icon: ui.IconBuild, Label: p.Label, Note: p.App}
		}
	}
	abort := make(chan struct{})
	g.mu.Lock()
	g.abort = abort
	g.mu.Unlock()
	go func() {
		selected, build, quit, aborted := ui.ConfirmBuilds(g.ctx, abort, os.Stdin, g.w, g.out, items)
		if quit {
			g.cancel()
			return
		}
		if aborted {
			select {
			case g.decisions <- loop.Decision{Reask: true}:
			case <-g.ctx.Done():
			}
			return
		}
		var chosen []loop.PendingItem
		if build {
			chosen = make([]loop.PendingItem, 0, len(selected))
			for _, i := range selected {
				chosen = append(chosen, pending[i])
			}
		} else {
			plural := "s"
			if len(pending) == 1 {
				plural = ""
			}
			ui.WriteLine(ui.SectionLog, g.w, g.out.Dim(fmt.Sprintf("— skipped (%d change%s still pending; edit to re-prompt)", len(pending), plural))+"\n")
		}
		select {
		case g.decisions <- loop.Decision{Selected: chosen}:
		case <-g.ctx.Done():
		}
	}()
}

func (g *buildGate) abortPrompt() {
	g.mu.Lock()
	ch := g.abort
	g.abort = nil
	g.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

// The ticker reads the tally while the loop updates it. Snapshot and reset it under the same lock.
type watchReporter struct {
	w     io.Writer
	out   ui.Colors
	log   logr.Logger
	prog  *progress
	total int
	nameW int
	multi bool // frame with a Plan/footer/Summary (more than one app)

	mu       sync.Mutex
	synced   int
	agg      loop.SyncStats
	degraded []string
	started  time.Time
	footer   *ui.Footer
}

func startWatchReporter(w io.Writer, out ui.Colors, log logr.Logger, prog *progress, apps []config.App, kubeContext string) *watchReporter {
	r := &watchReporter{w: w, out: out, log: log, prog: prog, total: len(apps), nameW: nameColWidth(apps), multi: len(apps) > 1, started: time.Now()}
	if !r.multi {
		return r
	}
	printPlan(w, out, apps, kubeContext)
	r.footer = ui.StartFooter(w, out, func() []string {
		r.mu.Lock()
		defer r.mu.Unlock()
		return summaryLines(out, r.total, r.synced, r.agg, r.degraded, time.Since(r.started), false)
	})
	return r
}

func (r *watchReporter) report(app string, stats loop.SyncStats, _ time.Duration) {
	summary, symbol := applyParts(r.out, stats)
	summary = withRetryCount(summary, r.prog.retriesFor(app))
	info := &ui.CommitInfo{Summary: summary, Symbol: symbol, NameW: r.nameW}
	r.mu.Lock()
	r.synced++
	r.agg.Add(stats)
	if stats.Degraded > 0 {
		r.degraded = append(r.degraded, app)
	}
	r.mu.Unlock()
	r.prog.finish(app, info)
}

func (r *watchReporter) onIdle(took time.Duration) {
	r.mu.Lock()
	synced, agg, degraded := r.synced, r.agg, r.degraded
	r.synced, r.agg, r.degraded = 0, loop.SyncStats{}, nil
	footer := r.footer
	r.footer = nil
	r.mu.Unlock()

	footer.Stop() // Stop accepts nil after initial convergence.
	timings := r.prog.takeTimings()
	if r.multi {
		printSummaryBlock(r.w, summaryLines(r.out, r.total, synced, agg, degraded, took, true))
		printTimings(r.w, r.out, timings)
	}
	r.log.Info("Finished, watching for changes")
}

// Stop the footer even if the loop exits before the first idle callback.
func (r *watchReporter) stop() {
	r.mu.Lock()
	footer := r.footer
	r.mu.Unlock()
	footer.Stop()
}
