package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/ui"
)

func offProgress(apps []config.App) (*progress, *bytes.Buffer) {
	var buf bytes.Buffer
	return newProgress(&buf, ui.NewColors(&buf), apps), &buf
}

func TestProgressFinish_CapturesAndDrainsTimings(t *testing.T) {
	prog, _ := offProgress([]config.App{{Name: "db"}})

	prog.pipeline("db").Deploy().Start()
	prog.finish("db", &ui.CommitInfo{Summary: "6 applied", Symbol: "✓"})

	entries := prog.takeTimings()
	if len(entries) != 1 || !strings.Contains(entries[0].line, "db") {
		t.Fatalf("finishing an app off a terminal should capture its recap line, got %+v", entries)
	}
	if drained := prog.takeTimings(); len(drained) != 0 {
		t.Errorf("takeTimings should reset the accumulator, second drain got %+v", drained)
	}
}

func TestProgressTakeTimings_SortsSlowestFirst(t *testing.T) {
	prog, _ := offProgress(nil)
	prog.timings = []timingEntry{
		{line: "shop", total: 5 * time.Second},
		{line: "api", total: 30 * time.Second},
		{line: "db", total: 2 * time.Second},
	}
	got := prog.takeTimings()
	order := []string{got[0].line, got[1].line, got[2].line}
	if want := []string{"api", "shop", "db"}; !equalStrings(order, want) {
		t.Errorf("recap should be slowest-first, got %v want %v", order, want)
	}
}

func TestPrintTimings_TitlesAndSkipsEmpty(t *testing.T) {
	var buf bytes.Buffer
	c := ui.NewColors(&buf)
	printTimings(&buf, c, nil)
	if buf.String() != "" {
		t.Errorf("an empty recap should print nothing, got %q", buf.String())
	}
	printTimings(&buf, c, []timingEntry{{line: "api  🔨 server 0.2s", total: time.Second}})
	if out := buf.String(); !strings.Contains(out, "Timings") || !strings.Contains(out, "api") {
		t.Errorf("printTimings should title the recap and list the entry, got %q", out)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
