package ui

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func items3() []PromptItem {
	return []PromptItem{
		{Icon: IconBuild, Label: "web", Note: "api-b"},
		{Icon: IconBuild, Label: "worker", Note: "api-b"},
		{Icon: IconDeploy, Label: "shop", Note: "manifests only"},
	}
}

func feed(m *buildPrompt, keys ...keyEvent) {
	for _, k := range keys {
		m.handle(k)
	}
}

func TestBuildPrompt_BuildAllIsTheDefault(t *testing.T) {
	m := newBuildPrompt(Colors{}, items3())
	feed(m, keyEnter)
	if !m.done || !m.build {
		t.Fatalf("Enter on the default should build, got done=%v build=%v", m.done, m.build)
	}
	if got := m.selected(); !slices.Equal(got, []int{0, 1, 2}) {
		t.Errorf("Build all should select every item, got %v", got)
	}
}

func TestBuildPrompt_SkipBuildsNothing(t *testing.T) {
	m := newBuildPrompt(Colors{}, items3())
	feed(m, keySpace, keyEnter)
	if !m.done || m.build {
		t.Fatalf("Skip should finish without building, got done=%v build=%v", m.done, m.build)
	}
	if got := m.selected(); len(got) != 0 {
		t.Errorf("Skip should select nothing, got %v", got)
	}
}

func TestBuildPrompt_SelectSubset(t *testing.T) {
	m := newBuildPrompt(Colors{}, items3())
	feed(m, keyDown, keySpace, keyDown, keyDown, keySpace, keyEnter)
	if !m.done || !m.build {
		t.Fatalf("a non-empty subset should build, got done=%v build=%v", m.done, m.build)
	}
	if m.all {
		t.Errorf("picking an item should turn the master off")
	}
	if got := m.selected(); !slices.Equal(got, []int{0, 2}) {
		t.Errorf("selected = %v, want [0 2] (the two toggled rows)", got)
	}
}

func TestBuildPrompt_ToggleAll(t *testing.T) {
	m := newBuildPrompt(Colors{}, items3())
	feed(m, keyAll)
	if got := m.selected(); len(got) != 0 {
		t.Fatalf("'a' on the default (all on) should clear it, got %v", got)
	}
	feed(m, keyAll)
	if got := m.selected(); !slices.Equal(got, []int{0, 1, 2}) {
		t.Errorf("'a' should restore all, got %v", got)
	}
}

func TestBuildPrompt_EmptySelectionIsSkip(t *testing.T) {
	m := newBuildPrompt(Colors{}, items3())
	feed(m, keyDown, keySpace, keySpace, keyEnter)
	if !m.done || m.build {
		t.Errorf("an empty selection must not build, got done=%v build=%v", m.done, m.build)
	}
}

func TestBuildPrompt_Quit(t *testing.T) {
	m := newBuildPrompt(Colors{}, items3())
	feed(m, keyQuit)
	if !m.done || !m.quit {
		t.Errorf("quit should finish with quit set, got done=%v quit=%v", m.done, m.quit)
	}
}

func TestBuildPrompt_Render(t *testing.T) {
	m := newBuildPrompt(Colors{}, items3())
	view := strings.Join(m.render(), "\n")
	if !strings.Contains(view, "❯ ◉ Rebuild all") {
		t.Errorf("view should point the cursor at the Rebuild-all master, got:\n%s", view)
	}
	for _, want := range []string{"3 changes pending", IconBuild, "web", "worker", IconDeploy, "shop", "manifests only"} {
		if !strings.Contains(view, want) {
			t.Errorf("view missing %q, got:\n%s", want, view)
		}
	}
	feed(m, keyDown, keySpace)
	picked := strings.Join(m.render(), "\n")
	for _, want := range []string{"◯", "◉"} {
		if !strings.Contains(picked, want) {
			t.Errorf("explicit selection missing %q, got:\n%s", want, picked)
		}
	}
}

func TestErasePrev(t *testing.T) {
	if got := erasePrev(0); got != "" {
		t.Errorf("erasePrev(0) = %q, want empty", got)
	}
	if got := erasePrev(1); got != eraseLine {
		t.Errorf("erasePrev(1) = %q, want one eraseLine", got)
	}
	if got, want := erasePrev(3), eraseLine+cursorUp+eraseLine+cursorUp+eraseLine; got != want {
		t.Errorf("erasePrev(3) = %q, want %q", got, want)
	}
}

func TestConfirmBuilds_NonTerminalFallsBackToBuildAll(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

	var out bytes.Buffer
	sel, build, quit, aborted := ConfirmBuilds(context.Background(), nil, r, &out, Colors{}, items3())
	if !build || quit || aborted {
		t.Fatalf("non-terminal should fall back to build-all, got build=%v quit=%v aborted=%v", build, quit, aborted)
	}
	if !slices.Equal(sel, []int{0, 1, 2}) {
		t.Errorf("fallback should select every item, got %v", sel)
	}
}

func noData([]byte) (int, error) { return 0, nil }

func TestPollLoop_AbortReturnsWithoutKeystroke(t *testing.T) {
	abort := make(chan struct{})
	close(abort)
	m := newBuildPrompt(Colors{}, items3())
	if got := pollLoop(context.Background(), abort, noData, m, func() {}); !got {
		t.Fatalf("closed abort should return aborted=true")
	}
	if m.done {
		t.Errorf("an aborted prompt must not be marked done/decided")
	}
}

func TestPollLoop_CtxCancelQuits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m := newBuildPrompt(Colors{}, items3())
	if got := pollLoop(ctx, make(chan struct{}), noData, m, func() {}); got {
		t.Errorf("ctx cancel is a quit, not an abort")
	}
	if !m.quit || !m.done {
		t.Errorf("ctx cancel should quit, got quit=%v done=%v", m.quit, m.done)
	}
}

func TestPollLoop_HandlesKeystroke(t *testing.T) {
	sent := false
	read := func(buf []byte) (int, error) {
		if !sent {
			sent = true
			return copy(buf, []byte{'\r'}), nil
		}
		return 0, nil
	}
	m := newBuildPrompt(Colors{}, items3())
	if got := pollLoop(context.Background(), make(chan struct{}), read, m, func() {}); got {
		t.Errorf("a confirm is not an abort")
	}
	if !m.done || !m.build {
		t.Errorf("Enter on the default should confirm build-all, got done=%v build=%v", m.done, m.build)
	}
}

// A pipe exercises nonblocking reads without requiring a terminal.
func TestPollReader_NonBlocking(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

	read, restore, err := pollReader(int(r.Fd()))
	if err != nil {
		t.Skipf("non-blocking reads unsupported on this platform: %v", err)
	}
	defer restore()

	buf := make([]byte, 16)
	if n, err := read(buf); n != 0 || err != nil {
		t.Errorf("empty queue should read (0, nil), got n=%d err=%v", n, err)
	}
	if _, err := w.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	// Poll because the next read need not see the byte yet.
	var got string
	for i := 0; i < 100 && got == ""; i++ {
		if n, err := read(buf); err != nil {
			t.Fatalf("read after write: %v", err)
		} else if n > 0 {
			got = string(buf[:n])
		} else {
			time.Sleep(time.Millisecond)
		}
	}
	if got != "hi" {
		t.Errorf("queued bytes should read back, got %q", got)
	}
}

func TestFlushInput_DiscardsBufferedBytes(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

	if err := r.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Skipf("read deadlines unsupported on this platform's pipes: %v", err)
	}
	_ = r.SetReadDeadline(time.Time{})

	if _, err := w.Write([]byte("\r\r\x1b[B")); err != nil {
		t.Fatal(err)
	}
	flushInput(r)

	_ = r.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	n, err := r.Read(make([]byte, 16))
	if n != 0 || !os.IsTimeout(err) {
		t.Fatalf("after flush, read got %d byte(s) (err=%v), want an empty queue", n, err)
	}
}

func TestDecodeKeys(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want []keyEvent
	}{
		{"arrow up", []byte{0x1b, '[', 'A'}, []keyEvent{keyUp}},
		{"arrow down", []byte{0x1b, '[', 'B'}, []keyEvent{keyDown}},
		{"space", []byte{' '}, []keyEvent{keySpace}},
		{"enter CR", []byte{'\r'}, []keyEvent{keyEnter}},
		{"enter LF", []byte{'\n'}, []keyEvent{keyEnter}},
		{"toggle all", []byte{'a'}, []keyEvent{keyAll}},
		{"vim down/up", []byte{'j', 'k'}, []keyEvent{keyDown, keyUp}},
		{"ctrl-c", []byte{0x03}, []keyEvent{keyQuit}},
		{"q is not quit", []byte{'q'}, nil},
		{"two arrows in one read", []byte{0x1b, '[', 'B', 0x1b, '[', 'B'}, []keyEvent{keyDown, keyDown}},
		{"ignored bytes", []byte{'z', '5'}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := decodeKeys(tc.in); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("decodeKeys(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}
