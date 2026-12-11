package ui

import (
	"strings"
	"testing"
)

func TestDisplayWidth(t *testing.T) {
	cases := []struct {
		s    string
		want int
	}{
		{"abc", 3},
		{"🔨", 2},
		{"📦", 2},
		{"🔨 rust", 7},
		{"あ", 2},
		{"a\x1b[1mb\x1b[0mc", 3},
		{"é", 1},       // e plus combining acute
		{"a\u200db", 2}, // zero-width joiner
	}
	for _, c := range cases {
		if got := displayWidth(c.s); got != c.want {
			t.Errorf("displayWidth(%q) = %d, want %d", c.s, got, c.want)
		}
	}
}

func TestClampANSI_KeepsLineWithinBudget(t *testing.T) {
	line := "🔨 bundle (shop)  loading metadata for a very long image reference"
	for _, budget := range []int{8, 12, 20, 30, 40} {
		got := clampANSI(line, budget)
		if w := displayWidth(got); w > budget {
			t.Errorf("clampANSI(_, %d) width = %d (>%d): %q", budget, w, budget, got)
		}
	}
}

func TestClampANSI_PassesShortLinesThrough(t *testing.T) {
	s := "✓ shop  0 applied"
	if got := clampANSI(s, 80); got != s {
		t.Errorf("clampANSI should not touch a fitting line: %q", got)
	}
}

func TestClampANSI_ResetsColorOnCut(t *testing.T) {
	got := clampANSI("\x1b[1mlong bold heading that overflows the budget\x1b[0m", 8)
	if !strings.HasSuffix(got, "\x1b[0m") {
		t.Errorf("clamped colored line must end with a reset: %q", got)
	}
	if w := displayWidth(got); w > 8 {
		t.Errorf("clamped colored line width = %d, want <= 8: %q", w, got)
	}
}
