package ui

import (
	"io"
	"os"
)

// Footer pins a summary below the live stages. It is inert off a terminal.
type Footer struct {
	active bool
}

// StartFooter calls render on each repaint. Return lines without trailing newlines
// and protect any state the caller updates concurrently.
func StartFooter(w io.Writer, c Colors, render func() []string) *Footer {
	f := &Footer{}
	if !isLive(w, c) {
		return f
	}
	f.active = true
	fd := int(w.(*os.File).Fd())
	liveTerm.setFooter(w, func() int { return cols(fd) }, func() int { return rows(fd) }, render)
	return f
}

// Stop removes the footer without committing it. The caller prints the final summary even off a terminal.
func (f *Footer) Stop() {
	if f == nil || !f.active {
		return
	}
	liveTerm.clearFooter()
}
