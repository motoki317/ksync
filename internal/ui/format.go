package ui

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"time"

	"golang.org/x/term"
)

var spinnerFrames = []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]|\r`)

var ansiOnly = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)

func cols(fd int) int {
	if w, _, err := term.GetSize(fd); err == nil && w > 0 {
		return w
	}
	return 80
}

func rows(fd int) int {
	if _, h, err := term.GetSize(fd); err == nil && h > 0 {
		return h
	}
	return 24
}

// Build tools use carriage returns as well as newlines for progress updates.
func lastNonEmptyLine(p []byte) string {
	fields := bytes.FieldsFunc(p, func(r rune) bool { return r == '\n' || r == '\r' })
	for i := len(fields) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(string(fields[i])); s != "" {
			return s
		}
	}
	return ""
}

func sanitizeLine(s string) string {
	s = ansiPattern.ReplaceAllString(s, "")
	return strings.Join(strings.Fields(s), " ")
}

func streamClean(s string) string {
	s = ansiOnly.ReplaceAllString(s, "")
	s = strings.TrimRight(s, "\r \t")
	if i := strings.LastIndexByte(s, '\r'); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// Elapsed colors a compact duration by how long the stage took.
func Elapsed(c Colors, d time.Duration) string {
	var bright, faint string
	switch {
	case d >= time.Minute:
		bright, faint = ansiRed, ansiFaintRed
	case d >= 10*time.Second:
		bright, faint = ansiYellow, ansiFaintYellow
	default:
		bright, faint = ansiGreen, ansiFaintGreen
	}
	return formatDuration(d,
		func(num string) string { return c.wrap(bright, num) },
		func(unit string) string { return c.wrap(faint, unit) },
	)
}

// Duration formats a compact elapsed time without color.
func Duration(d time.Duration) string {
	plain := func(s string) string { return s }
	return formatDuration(d, plain, plain)
}

func formatDuration(d time.Duration, num, unit func(string) string) string {
	if d < time.Minute {
		if d < 10*time.Second {
			return num(fmt.Sprintf("%.1f", d.Seconds())) + unit("s")
		}
		return num(fmt.Sprintf("%d", int(d.Seconds()))) + unit("s")
	}
	m := int(d.Minutes())
	s := int(d.Seconds()) - m*60
	return num(fmt.Sprintf("%d", m)) + unit("m") + num(fmt.Sprintf("%02d", s)) + unit("s")
}
