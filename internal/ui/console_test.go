package ui

import (
	"bytes"
	"strings"
	"sync"
	"testing"
)

// Use *fakeItem: finishItem compares interface values, and a struct containing a slice is not comparable.
type fakeItem struct{ ls []string }

func (f *fakeItem) lines(rune) []string { return f.ls }

func item(lines ...string) *fakeItem { return &fakeItem{ls: lines} }

func cols80() int { return 80 }

func bigRows() int { return 1000 }

func newConsole(w *bytes.Buffer) *console {
	return &console{w: w, cols: cols80, rows: bigRows}
}

func TestConsole_AllActiveItemsRendered(t *testing.T) {
	var buf bytes.Buffer
	c := newConsole(&buf)
	c.addItem(&buf, cols80, bigRows, item("build shop"))
	c.addItem(&buf, cols80, bigRows, item("build depot"))
	c.stopTicker()

	got := buf.String()
	if !strings.Contains(got, "build shop") || !strings.Contains(got, "build depot") {
		t.Errorf("both active items should be rendered, got:\n%q", got)
	}
}

func TestConsole_LinePrintsAboveBlock(t *testing.T) {
	var buf bytes.Buffer
	c := newConsole(&buf)
	c.addItem(&buf, cols80, bigRows, item("build shop"))
	buf.Reset()
	c.line(SectionLog, &buf, "✓ postgres  0 applied\n")
	c.stopTicker()

	got := buf.String()
	if !strings.HasPrefix(got, eraseLine) {
		t.Errorf("line() should erase the block first, got:\n%q", got)
	}
	if i := strings.Index(got, "✓ postgres"); i < 0 || strings.Index(got, "build shop") < i {
		t.Errorf("status line should be printed above the repainted block, got:\n%q", got)
	}
}

func TestConsole_FinishPrintsDoneAndKeepsOthers(t *testing.T) {
	var buf bytes.Buffer
	c := newConsole(&buf)
	t1, t2 := item("build shop"), item("build depot")
	c.addItem(&buf, cols80, bigRows, t1)
	c.addItem(&buf, cols80, bigRows, t2)
	buf.Reset()
	c.finishItem(t1, "✓ build shop  (6.1s)\n")
	c.stopTicker()

	got := buf.String()
	if !strings.Contains(got, "✓ build shop  (6.1s)") {
		t.Errorf("committed line missing: %q", got)
	}
	if !strings.Contains(got, "build depot") {
		t.Errorf("remaining item should still be rendered: %q", got)
	}
}

func TestConsole_LinePlainWhenNoBlock(t *testing.T) {
	var buf bytes.Buffer
	c := newConsole(&buf)
	c.line(SectionLog, &buf, "✓ postgres  0 applied\n")
	if got := buf.String(); got != "✓ postgres  0 applied\n" {
		t.Errorf("plain line should not be decorated, got %q", got)
	}
}

func TestConsole_FooterRendersBelowAndPersists(t *testing.T) {
	var buf bytes.Buffer
	c := newConsole(&buf)
	build := item("build shop")
	c.addItem(&buf, cols80, bigRows, build)
	c.setFooter(&buf, cols80, bigRows, func() []string { return []string{"Summary", "  Apps  1/2 synced"} })
	buf.Reset()
	c.finishItem(build, "✓ build shop  (4s)\n")
	c.stopTicker()

	got := buf.String()
	if !strings.Contains(got, "✓ build shop  (4s)") {
		t.Errorf("finished item's committed line missing: %q", got)
	}
	if !strings.Contains(got, "Summary") || !strings.Contains(got, "1/2 synced") {
		t.Errorf("multi-line footer should persist after the last item finishes: %q", got)
	}
}

func TestConsole_LineAboveFooterOnly(t *testing.T) {
	var buf bytes.Buffer
	c := newConsole(&buf)
	c.setFooter(&buf, cols80, bigRows, func() []string { return []string{"Summary", "  Apps  0/4 synced"} })
	buf.Reset()
	c.line(SectionLog, &buf, "✓ postgres  0 applied\n")
	c.stopTicker()

	got := buf.String()
	if !strings.HasPrefix(got, eraseLine) {
		t.Errorf("line() should erase the footer block first: %q", got)
	}
	if i := strings.Index(got, "✓ postgres"); i < 0 || strings.Index(got, "Summary") < i {
		t.Errorf("status line should print above the repainted footer: %q", got)
	}
}

func TestConsole_DrawBlockClampsToWidth(t *testing.T) {
	var buf bytes.Buffer
	const width = 24
	c := &console{w: &buf, cols: func() int { return width }, rows: bigRows}
	c.items = append(c.items,
		item("🔨 bundle (shop)  loading metadata for a very long image reference :nonroot"),
		item("📦 some-other-build"),
	)
	c.drawBlock()
	c.stopTicker()

	for _, ln := range strings.Split(buf.String(), "\n") {
		if w := displayWidth(ln); w > width {
			t.Errorf("painted line is %d cols, exceeds terminal width %d: %q", w, width, ln)
		}
	}
}

func TestConsole_ClampsToHeight(t *testing.T) {
	var buf bytes.Buffer
	c := &console{w: &buf, cols: cols80, rows: func() int { return 6 }}
	for i := 0; i < 6; i++ {
		c.items = append(c.items, item("group-"+string(rune('a'+i))))
	}
	c.setFooter(&buf, cols80, func() int { return 6 }, func() []string { return []string{"Summary", "  Apps  0/6"} })
	buf.Reset()
	c.refresh()
	c.stopTicker()

	got := buf.String()
	if strings.Count(got, "\n") != 4 {
		t.Errorf("block should be clamped to 5 rows, got:\n%q", got)
	}
	if !strings.Contains(got, "… 5 more") {
		t.Errorf("elision marker should report the dropped groups, got:\n%q", got)
	}
	if !strings.Contains(got, "Summary") || !strings.Contains(got, "Apps  0/6") {
		t.Errorf("footer must be kept in full under the clamp, got:\n%q", got)
	}
}

func TestConsole_ConcurrentChurnIsRaceFree(t *testing.T) {
	var buf bytes.Buffer
	c := newConsole(&buf)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			it := item("build x")
			c.addItem(&buf, cols80, bigRows, it)
			for j := 0; j < 50; j++ {
				c.line(SectionLog, &buf, "LINE\n")
			}
			c.finishItem(it, "✓ build x\n")
		}()
	}
	wg.Wait()
	c.mu.Lock()
	c.stopTicker()
	c.mu.Unlock()
}
