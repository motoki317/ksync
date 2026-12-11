package ui

import (
	"strings"
	"unicode"

	"golang.org/x/text/width"
)

// Cursor-up erases physical rows. Count columns, not runes, so wide glyphs do not wrap onto another row.

func runeWidth(r rune) int {
	switch {
	case r == 0:
		return 0
	case unicode.Is(unicode.Mn, r), unicode.Is(unicode.Me, r): // combining marks and variation selectors
		return 0
	case r == 0x200d, r == 0xfeff, r >= 0x200b && r <= 0x200f: // zero-width format characters, including the joiner
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	}
	return 1
}

// CSI sequences occupy no display columns.
func ansiAt(rs []rune, i int) (string, int) {
	if rs[i] != 0x1b || i+1 >= len(rs) || rs[i+1] != '[' {
		return "", 0
	}
	j := i + 2
	for j < len(rs) && (rs[j] < 0x40 || rs[j] > 0x7e) { // CSI final bytes range from 0x40 to 0x7e
		j++
	}
	if j < len(rs) {
		j++
	}
	return string(rs[i:j]), j - i
}

func displayWidth(s string) int {
	rs := []rune(s)
	w := 0
	for i := 0; i < len(rs); {
		if _, n := ansiAt(rs, i); n > 0 {
			i += n
			continue
		}
		w += runeWidth(rs[i])
		i++
	}
	return w
}

// A cut inside styled text needs a reset so its color does not bleed into the next line.
func clampANSI(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if displayWidth(s) <= max {
		return s
	}
	budget := max - 1
	rs := []rune(s)
	var b strings.Builder
	w, sawSGR := 0, false
	for i := 0; i < len(rs); {
		if seq, n := ansiAt(rs, i); n > 0 {
			b.WriteString(seq)
			sawSGR = sawSGR || strings.HasSuffix(seq, "m")
			i += n
			continue
		}
		rw := runeWidth(rs[i])
		if w+rw > budget {
			break
		}
		b.WriteRune(rs[i])
		w += rw
		i++
	}
	b.WriteString("…")
	if sawSGR {
		b.WriteString("\x1b[0m")
	}
	return b.String()
}
