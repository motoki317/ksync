package ui

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// Permanent writes and live repaints share one terminal. Serialize them so a status
// line cannot land inside a spinner row.
var liveTerm = &console{}

const eraseLine = "\r\x1b[K"

const cursorUp = "\x1b[1A"

// Leave room for terminals that draw a glyph wider than expected or wrap at the last column.
const liveMargin = 2

// Section identifies committed output. The console separates different sections with one
// blank line, so callers must not add their own separators.
type Section int

const (
	sectionNone Section = iota
	SectionLog
	SectionPlan
	SectionSummary
	SectionTimings
	SectionPipeline
)

type blockItem interface {
	lines(frame rune) []string
}

type console struct {
	mu     sync.Mutex
	w      io.Writer
	cols   func() int
	rows   func() int
	items  []blockItem
	footer func() []string
	shown  int
	frame  int

	lastKind  Section
	lastBlank bool

	ticker *time.Ticker
	stop   chan struct{}
}

// Caller holds c.mu.
func (c *console) needSep(kind Section) bool {
	return c.lastKind != sectionNone && c.lastKind != kind && !c.lastBlank
}

func endsWithBlankLine(s string) bool {
	return s == "\n" || strings.HasSuffix(s, "\n\n")
}

// Caller holds c.mu.
func (c *console) attach(w io.Writer, cols, rows func() int) {
	if c.w == nil {
		c.w, c.cols, c.rows = w, cols, rows
	}
}

func (c *console) budget() int {
	w := 80
	if c.cols != nil {
		if n := c.cols(); n > 0 {
			w = n
		}
	}
	if w-liveMargin < 1 {
		return 1
	}
	return w - liveMargin
}

// Reserve a row so a committed line cannot scroll the top of the block beyond cursor-up reach.
func (c *console) rowBudget() int {
	if c.rows == nil {
		return 1 << 30
	}
	if n := c.rows(); n > 1 {
		return n - 1
	}
	return 1
}

// Caller holds c.mu.
func (c *console) blockEmpty() bool { return len(c.items) == 0 && c.footer == nil }

func (c *console) addItem(w io.Writer, cols, rows func() int, it blockItem) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attach(w, cols, rows)
	if c.blockEmpty() {
		c.beginBlock()
	}
	c.eraseBlock()
	c.items = append(c.items, it)
	c.drawBlock()
	c.ensureTicker()
}

// Caller holds c.mu with an empty block and a bound writer.
func (c *console) beginBlock() {
	if c.needSep(SectionPipeline) {
		_, _ = io.WriteString(c.w, "\n")
	}
	c.lastKind, c.lastBlank = SectionPipeline, true
}

func (c *console) finishItem(it blockItem, doneLine string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.eraseBlock()
	if doneLine != "" {
		if c.needSep(SectionPipeline) {
			_, _ = io.WriteString(c.w, "\n")
		}
		_, _ = io.WriteString(c.w, doneLine)
		c.lastKind, c.lastBlank = SectionPipeline, endsWithBlankLine(doneLine)
	}
	for i, x := range c.items {
		if x == it {
			c.items = append(c.items[:i], c.items[i+1:]...)
			break
		}
	}
	c.drawBlock()
	if c.blockEmpty() {
		c.stopTicker()
	}
}

func (c *console) refresh() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shown == 0 && c.blockEmpty() {
		return
	}
	c.eraseBlock()
	c.drawBlock()
}

// The ticker calls render concurrently with updates to the state it reads.
func (c *console) setFooter(w io.Writer, cols, rows func() int, render func() []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attach(w, cols, rows)
	if c.blockEmpty() {
		c.beginBlock()
	}
	c.eraseBlock()
	c.footer = render
	c.drawBlock()
	c.ensureTicker()
}

func (c *console) clearFooter() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.eraseBlock()
	c.footer = nil
	c.drawBlock()
	if c.blockEmpty() {
		c.stopTicker()
	}
}

func (c *console) line(kind Section, w io.Writer, s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.commit(kind, w, s)
}

// Caller holds c.mu. Until the first block binds a writer, w is the destination.
func (c *console) commit(kind Section, w io.Writer, s string) {
	target := c.w
	if target == nil {
		target = w
	}
	c.eraseBlock()
	if c.needSep(kind) {
		_, _ = io.WriteString(target, "\n")
	}
	_, _ = io.WriteString(target, s)
	c.lastKind, c.lastBlank = kind, endsWithBlankLine(s)
	c.drawBlock()
}

// Caller holds c.mu.
func (c *console) eraseBlock() {
	if c.shown == 0 {
		return
	}
	_, _ = io.WriteString(c.w, eraseLine)
	for i := 1; i < c.shown; i++ {
		_, _ = io.WriteString(c.w, cursorUp+eraseLine)
	}
	c.shown = 0
}

// Caller holds c.mu and has erased the previous block.
func (c *console) drawBlock() {
	frame := spinnerFrames[c.frame%len(spinnerFrames)]
	var itemLines []string
	for _, it := range c.items {
		itemLines = append(itemLines, it.lines(frame)...)
	}
	var footerLines []string
	if c.footer != nil {
		if len(itemLines) > 0 {
			footerLines = append(footerLines, "")
		}
		footerLines = append(footerLines, c.footer()...)
	}
	lines := clampRows(itemLines, footerLines, c.rowBudget())
	budget := c.budget()
	for i, s := range lines {
		if i > 0 {
			_, _ = io.WriteString(c.w, "\n")
		}
		_, _ = io.WriteString(c.w, clampANSI(s, budget))
	}
	c.shown = len(lines)
}

// Trim item rows before the footer: once a row scrolls off screen, cursor-up cannot erase it.
func clampRows(itemLines, footerLines []string, maxRows int) []string {
	total := len(itemLines) + len(footerLines)
	if total <= maxRows {
		return append(itemLines, footerLines...)
	}
	keep := maxRows - len(footerLines) - 1
	if keep < 0 {
		keep = 0
	}
	if keep > len(itemLines) {
		keep = len(itemLines)
	}
	dropped := len(itemLines) - keep
	out := make([]string, 0, keep+1+len(footerLines))
	out = append(out, itemLines[:keep]...)
	out = append(out, fmt.Sprintf("    … %d more", dropped))
	out = append(out, footerLines...)
	return out
}

func (c *console) ensureTicker() {
	if c.ticker != nil {
		return
	}
	c.ticker = time.NewTicker(100 * time.Millisecond)
	c.stop = make(chan struct{})
	// Each animation needs its own ticker and stop channel. The next run reuses these fields.
	go c.animate(c.ticker, c.stop)
}

func (c *console) stopTicker() {
	if c.ticker == nil {
		return
	}
	c.ticker.Stop()
	close(c.stop)
	c.ticker, c.stop = nil, nil
}

func (c *console) animate(tk *time.Ticker, stop chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case <-tk.C:
			c.mu.Lock()
			c.frame++
			c.eraseBlock()
			c.drawBlock()
			c.mu.Unlock()
		}
	}
}

// WriteLine commits s above any live block. Supply its section and trailing newline.
func WriteLine(kind Section, w io.Writer, s string) { liveTerm.line(kind, w, s) }
