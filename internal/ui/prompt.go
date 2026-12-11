package ui

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"
)

// PromptItem identifies a build by its name and app, or a manifest change by its app
// and the note "manifests only". Icon identifies the kind of work.
type PromptItem struct {
	Icon  string
	Label string
	Note  string
}

type keyEvent int

const (
	keyNone keyEvent = iota
	keyUp
	keyDown
	keySpace
	keyEnter
	keyAll
	keyQuit
)

type buildPrompt struct {
	c     Colors
	items []PromptItem

	cursor  int
	all     bool
	checked []bool

	done  bool
	build bool
	quit  bool
}

func newBuildPrompt(c Colors, items []PromptItem) *buildPrompt {
	return &buildPrompt{c: c, items: items, all: true, checked: make([]bool, len(items))}
}

func (m *buildPrompt) handle(k keyEvent) {
	switch k {
	case keyQuit:
		m.quit, m.done = true, true
	case keyUp:
		if m.cursor > 0 {
			m.cursor--
		}
	case keyDown:
		if m.cursor < len(m.items) {
			m.cursor++
		}
	case keySpace:
		m.toggle(m.cursor)
	case keyAll:
		m.setAll(!m.all)
	case keyEnter:
		m.build = m.all || m.anyChecked()
		m.done = true
	}
}

func (m *buildPrompt) toggle(row int) {
	if row == 0 {
		m.setAll(!m.all)
		return
	}
	i := row - 1
	if m.all {
		m.setAll(false)
		m.checked[i] = true
		return
	}
	m.checked[i] = !m.checked[i]
}

func (m *buildPrompt) setAll(on bool) {
	m.all = on
	if !on {
		for i := range m.checked {
			m.checked[i] = false
		}
	}
}

func (m *buildPrompt) anyChecked() bool {
	for _, ck := range m.checked {
		if ck {
			return true
		}
	}
	return false
}

func (m *buildPrompt) selected() []int {
	var out []int
	for i := range m.items {
		if m.all || m.checked[i] {
			out = append(out, i)
		}
	}
	return out
}

func (m *buildPrompt) render() []string {
	plural := "s"
	if len(m.items) == 1 {
		plural = ""
	}
	lines := []string{
		"",
		m.c.Bold(fmt.Sprintf("%d change%s pending", len(m.items), plural)) + m.c.Dim(" — rebuild & deploy?"),
		"",
		m.prefix(0) + m.box(m.all, false) + " " + m.c.Bold("Rebuild all"),
	}
	labelW := 0
	for _, it := range m.items {
		if w := displayWidth(it.Label); w > labelW {
			labelW = w
		}
	}
	for i, it := range m.items {
		box := m.box(m.all || m.checked[i], m.all)
		label := it.Label + strings.Repeat(" ", labelW-displayWidth(it.Label))
		body := fmt.Sprintf("%s %s  %s", it.Icon, label, it.Note)
		if m.all {
			body = m.c.Dim(body)
		} else {
			body = fmt.Sprintf("%s %s  %s", it.Icon, label, m.c.Dim(it.Note))
		}
		row := m.prefix(i+1) + "  " + box + " " + body
		lines = append(lines, strings.TrimRight(row, " "))
	}
	return append(lines, "", m.c.Dim("↑/↓ move · Space toggle · Enter confirm"))
}

func (m *buildPrompt) prefix(row int) string {
	if row == m.cursor {
		return m.c.Cyan("❯ ")
	}
	return "  "
}

func (m *buildPrompt) box(filled, implied bool) string {
	if !filled {
		return m.c.Dim("◯")
	}
	if implied {
		return m.c.Dim("◉")
	}
	return m.c.Green("◉")
}

const pollInterval = 25 * time.Millisecond

// ConfirmBuilds shows nonempty items on out and reads in: build selected indices, skip, quit watch,
// or abort for fresh changes. A blocking read delays cancellation and abort until it returns.
func ConfirmBuilds(ctx context.Context, abort <-chan struct{}, in *os.File, out io.Writer, c Colors, items []PromptItem) (selected []int, build, quit, aborted bool) {
	m := newBuildPrompt(c, items)
	fd := int(in.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return allIndices(len(items)), true, false, false
	}
	defer func() { _ = term.Restore(fd, old) }()

	// Discard cooked-mode input so a queued Enter cannot confirm the picker before it appears.
	flushInput(in)

	budget := cols(fd) - liveMargin
	shown := 0
	paint := func() {
		lines := m.render()
		var b strings.Builder
		b.WriteString(erasePrev(shown))
		for i, ln := range lines {
			if i > 0 {
				b.WriteString("\r\n") // raw mode needs an explicit carriage return
			}
			b.WriteString(clampANSI(ln, budget))
		}
		_, _ = io.WriteString(out, b.String())
		shown = len(lines)
	}

	paint()
	if read, restore, perr := pollReader(fd); perr == nil {
		defer restore() // restore blocking mode before the terminal attributes
		aborted = pollLoop(ctx, abort, read, m, paint)
	} else {
		aborted = blockingLoop(ctx, abort, in, m, paint)
	}
	_, _ = io.WriteString(out, erasePrev(shown))
	switch {
	case aborted:
		return nil, false, false, true
	case m.quit:
		return nil, false, true, false
	default:
		return m.selected(), m.build, false, false
	}
}

func pollLoop(ctx context.Context, abort <-chan struct{}, read func([]byte) (int, error), m *buildPrompt, paint func()) bool {
	buf := make([]byte, 32)
	for !m.done {
		n, rerr := read(buf)
		if rerr != nil {
			m.quit, m.done = true, true
			break
		}
		if n > 0 {
			for _, k := range decodeKeys(buf[:n]) {
				m.handle(k)
				if m.done {
					break
				}
			}
			if !m.done {
				paint()
			}
			continue
		}
		select {
		case <-ctx.Done():
			m.quit, m.done = true, true
		case <-abort:
			return true
		case <-time.After(pollInterval):
		}
	}
	return false
}

// A blocking read cannot observe cancellation or abort until it returns.
func blockingLoop(ctx context.Context, abort <-chan struct{}, in *os.File, m *buildPrompt, paint func()) bool {
	buf := make([]byte, 32)
	for !m.done {
		n, rerr := in.Read(buf)
		if rerr != nil {
			m.quit, m.done = true, true
			break
		}
		select {
		case <-ctx.Done():
			m.quit, m.done = true, true
		case <-abort:
			return true
		default:
		}
		if m.done {
			break
		}
		for _, k := range decodeKeys(buf[:n]) {
			m.handle(k)
			if m.done {
				break
			}
		}
		if !m.done {
			paint()
		}
	}
	return false
}

func erasePrev(n int) string {
	if n == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(eraseLine)
	for i := 1; i < n; i++ {
		b.WriteString(cursorUp + eraseLine)
	}
	return b.String()
}

const flushDrain = 20 * time.Millisecond

// Some terminal FDs reject read deadlines. Probe first so draining an empty queue cannot block.
func flushInput(in *os.File) {
	if err := in.SetReadDeadline(time.Now().Add(flushDrain)); err != nil {
		drainTTY(in)
		return
	}
	buf := make([]byte, 256)
	for {
		n, err := in.Read(buf)
		if err != nil || n == 0 {
			_ = in.SetReadDeadline(time.Time{})
			return
		}
		_ = in.SetReadDeadline(time.Now().Add(flushDrain))
	}
}

func allIndices(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

func decodeKeys(b []byte) []keyEvent {
	var keys []keyEvent
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case 0x1b: // ESC introduces an arrow sequence
			if i+2 < len(b) && b[i+1] == '[' {
				switch b[i+2] {
				case 'A':
					keys = append(keys, keyUp)
				case 'B':
					keys = append(keys, keyDown)
				}
				i += 2
			}
		case '\r', '\n':
			keys = append(keys, keyEnter)
		case ' ':
			keys = append(keys, keySpace)
		case 'a', 'A':
			keys = append(keys, keyAll)
		case 'k':
			keys = append(keys, keyUp)
		case 'j':
			keys = append(keys, keyDown)
		case 0x03, 0x04: // Ctrl-C, Ctrl-D
			keys = append(keys, keyQuit)
		}
	}
	return keys
}
