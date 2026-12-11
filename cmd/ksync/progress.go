package main

import (
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/ui"
)

// An app name identifies one live pipeline because runs of the same app never overlap.
type progress struct {
	w      io.Writer
	colors ui.Colors
	expand map[string]bool

	mu      sync.Mutex
	pipes   map[string]*ui.Pipeline
	timings []timingEntry
	retries map[string]int
}

type timingEntry struct {
	line  string
	total time.Duration
}

func newProgress(w io.Writer, colors ui.Colors, apps []config.App) *progress {
	expand := make(map[string]bool, len(apps))
	for _, a := range apps {
		expand[a.Name] = len(a.Build) > 0
	}
	return &progress{w: w, colors: colors, expand: expand, pipes: make(map[string]*ui.Pipeline)}
}

func (p *progress) takeTimings() []timingEntry {
	p.mu.Lock()
	entries := p.timings
	p.timings = nil
	p.mu.Unlock()
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].total > entries[j].total })
	return entries
}

func (p *progress) recordRetries(app string, n int) {
	p.mu.Lock()
	if p.retries == nil {
		p.retries = make(map[string]int)
	}
	p.retries[app] = n
	p.mu.Unlock()
}

func (p *progress) retriesFor(app string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := p.retries[app]
	delete(p.retries, app)
	return n
}

func (p *progress) pipeline(app string) *ui.Pipeline {
	p.mu.Lock()
	defer p.mu.Unlock()
	pipe := p.pipes[app]
	if pipe == nil {
		pipe = ui.StartPipeline(p.w, p.colors, app, p.expand[app])
		pipe.Deploy()
		p.pipes[app] = pipe
	}
	return pipe
}

func (p *progress) finish(app string, info *ui.CommitInfo) {
	p.mu.Lock()
	pipe := p.pipes[app]
	delete(p.pipes, app)
	p.mu.Unlock()
	if pipe != nil {
		if info == nil {
			pipe.Discard()
			return
		}
		pipe.Finish(*info)
		// Capture the recap now: the pipeline is gone by batch end.
		if line, total, ok := pipe.Recap(*info); ok {
			p.mu.Lock()
			p.timings = append(p.timings, timingEntry{line: line, total: total})
			p.mu.Unlock()
		}
		return
	}
	if info != nil {
		var b strings.Builder
		for _, ln := range info.Above {
			b.WriteString(ln + "\n")
		}
		b.WriteString(ui.DeployLine(p.colors, app, "Deploy", info.Summary, info.Symbol, 0, info.NameW) + "\n")
		ui.WriteLine(ui.SectionPipeline, p.w, b.String())
	}
}
