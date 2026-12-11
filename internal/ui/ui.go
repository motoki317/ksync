// Package ui formats terminal progress and logs. Redirected output stays plain.
package ui

import (
	"io"
	"os"

	"golang.org/x/term"
)

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[90m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"

	// Terminals without SGR faint support still show the hue.
	ansiFaintRed    = "\x1b[2;31m"
	ansiFaintGreen  = "\x1b[2;32m"
	ansiFaintYellow = "\x1b[2;33m"
)

// Colors returns plain text when color is disabled.
type Colors struct{ on bool }

// NewColors decides whether to colorize output for w: never when NO_COLOR is
// set (the de-facto standard) or when w is not a terminal (pipes, files, CI).
func NewColors(w io.Writer) Colors {
	return Colors{on: colorEnabled(w)}
}

func colorEnabled(w io.Writer) bool {
	if _, ok := os.LookupEnv("NO_COLOR"); ok {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

func isLive(w io.Writer, c Colors) bool {
	f, ok := w.(*os.File)
	return ok && c.Enabled() && term.IsTerminal(int(f.Fd()))
}

func (c Colors) Enabled() bool { return c.on }

func (c Colors) wrap(code, s string) string {
	if !c.on {
		return s
	}
	return code + s + ansiReset
}

func (c Colors) Bold(s string) string   { return c.wrap(ansiBold, s) }
func (c Colors) Dim(s string) string    { return c.wrap(ansiDim, s) }
func (c Colors) Red(s string) string    { return c.wrap(ansiRed, s) }
func (c Colors) Green(s string) string  { return c.wrap(ansiGreen, s) }
func (c Colors) Yellow(s string) string { return c.wrap(ansiYellow, s) }
func (c Colors) Cyan(s string) string   { return c.wrap(ansiCyan, s) }
