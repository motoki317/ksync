package ui

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func resetLiveTerm() {
	liveTerm.mu.Lock()
	liveTerm.lastKind, liveTerm.lastBlank = sectionNone, false
	liveTerm.mu.Unlock()
}

func TestStage_OffTerminalEventStreamsWithPrefix(t *testing.T) {
	t.Cleanup(resetLiveTerm)
	resetLiveTerm()
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "shop", false, clk)
	d := p.Deploy()
	d.Start()
	clk.add(2 * time.Second)
	d.Event("⚠", "apply failed (attempt 1, retrying in 1s): Route/team-a/main: no matches for kind")

	out := buf.String()
	if !strings.Contains(out, "shop deploy [2.0s] "+p.c.Dim("│")+" apply failed (attempt 1, retrying in 1s): Route/team-a/main: no matches for kind") {
		t.Errorf("off-terminal Event should stream with the deploy prefix, got:\n%s", out)
	}
}

func TestStage_TerminalEventCommitsSymbolAppText(t *testing.T) {
	t.Cleanup(resetLiveTerm)
	resetLiveTerm()
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "shop", false, clk)
	p.tty = true
	d := p.Deploy()
	d.Start()
	d.Event("⚠", "apply failed (attempt 1, retrying in 1s): reason")

	if out := buf.String(); !strings.Contains(out, "⚠ shop  apply failed (attempt 1, retrying in 1s): reason") {
		t.Errorf("terminal Event should commit '<symbol> <app>  <text>', got:\n%s", out)
	}
}

func TestStage_SetTailQuietDoesNotStreamOffTerminal(t *testing.T) {
	t.Cleanup(resetLiveTerm)
	resetLiveTerm()
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "shop", false, clk)
	d := p.Deploy()
	d.Start()

	d.SetTailQuiet("retrying after apply failure (attempt 2, next in 2s)")
	if strings.Contains(buf.String(), "retrying after apply failure") {
		t.Errorf("SetTailQuiet must not stream off a terminal, got:\n%s", buf.String())
	}
	d.SetTail("waiting for health  1 not ready")
	if !strings.Contains(buf.String(), "waiting for health  1 not ready") {
		t.Errorf("SetTail should still stream off a terminal, got:\n%s", buf.String())
	}
}

func TestStage_OffTerminalStreamsBuildLines(t *testing.T) {
	t.Cleanup(resetLiveTerm)
	resetLiveTerm()
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "shop", true, clk)
	b := p.Build("ui")
	_, _ = b.Write([]byte("Compiling foo v0.1.0\nCompiling bar v0.2.0\n"))
	clk.add(61 * time.Second)
	b.Done(nil)

	out := buf.String()
	for _, want := range []string{
		"shop/ui build [0.0s] │ Compiling foo v0.1.0",
		"shop/ui build [0.0s] │ Compiling bar v0.2.0",
		"shop/ui build [1m01s] │ ✓",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("streamed build output should contain %q, got:\n%s", want, out)
		}
	}
}

func TestStage_OffTerminalPrefixesRunningElapsed(t *testing.T) {
	t.Cleanup(resetLiveTerm)
	resetLiveTerm()
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "shop", true, clk)
	b := p.Build("ui")
	_, _ = b.Write([]byte("early\n"))
	clk.add(15 * time.Second)
	_, _ = b.Write([]byte("later\n"))
	b.Done(nil)

	out := buf.String()
	for _, want := range []string{
		"shop/ui build [0.0s] │ early",
		"shop/ui build [15s] │ later",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("streamed line should carry its running elapsed, want %q, got:\n%s", want, out)
		}
	}
}

func TestStage_OffTerminalFlushesPartialLineOnDone(t *testing.T) {
	t.Cleanup(resetLiveTerm)
	resetLiveTerm()
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "shop", true, clk)
	b := p.Build("ui")
	_, _ = b.Write([]byte("final line without newline"))
	b.Done(nil)
	if !strings.Contains(buf.String(), "shop/ui build [0.0s] │ final line without newline") {
		t.Errorf("a trailing partial line should flush on Done, got:\n%s", buf.String())
	}
}

func TestStreamClean(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"plain keeps inner spacing", "#5 [2/4] RUN echo  hi", "#5 [2/4] RUN echo  hi"},
		{"CRLF residue keeps text", "building\r", "building"},
		{"interior CR takes final", "a\rb", "b"},
		{"multiple CR takes last", "10%\r50%\r100%", "100%"},
		{"ANSI erase before redraw", "\x1b[2K\rDownloading 50%", "Downloading 50%"},
		{"ANSI color stripped", "\x1b[32mok\x1b[0m", "ok"},
		{"trailing spaces trimmed", "done   ", "done"},
		{"empty", "", ""},
		{"space-cleared keeps last frame", "progress\r   ", "progress"},
	} {
		if got := streamClean(tc.in); got != tc.want {
			t.Errorf("%s: streamClean(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestStage_OffTerminalCollapsesCarriageReturnRedraw(t *testing.T) {
	t.Cleanup(resetLiveTerm)
	resetLiveTerm()
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "shop", true, clk)
	b := p.Build("ui")
	_, _ = b.Write([]byte("Downloading 10%\rDownloading 100%\n"))
	b.Done(nil)

	out := buf.String()
	if !strings.Contains(out, "shop/ui build [0.0s] │ Downloading 100%") {
		t.Errorf("a carriage-return redraw should stream its final text, got:\n%s", out)
	}
	if strings.Contains(out, "Downloading 10%Downloading 100%") {
		t.Errorf("the overwritten prefix must not survive the redraw, got:\n%s", out)
	}
}

func TestStage_OffTerminalBuildFailureNoReDump(t *testing.T) {
	t.Cleanup(resetLiveTerm)
	resetLiveTerm()
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "shop", true, clk)
	b := p.Build("ui")
	_, _ = b.Write([]byte("step 1\nERROR: it broke\n"))
	b.Done(errors.New("exit 1"))

	out := buf.String()
	if !strings.Contains(out, "shop/ui build [0.0s] │ ERROR: it broke") {
		t.Errorf("the failing line should have streamed, got:\n%s", out)
	}
	if !strings.Contains(out, "shop/ui build [0.0s] │ ✗") {
		t.Errorf("a build failure should print a ✗ result line, got:\n%s", out)
	}
	if strings.Contains(out, "output ───") {
		t.Errorf("a build's output already streamed, so it must not be re-dumped, got:\n%s", out)
	}
	if n := strings.Count(out, "ERROR: it broke"); n != 1 {
		t.Errorf("the failing line should appear exactly once, got %d:\n%s", n, out)
	}
}

func TestStage_OffTerminalImportNoStreamDumpsOnFailure(t *testing.T) {
	t.Cleanup(resetLiveTerm)
	resetLiveTerm()
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "shop", true, clk)
	i := p.Import("ui")
	_, _ = i.Write([]byte("importing image abc\n"))
	i.Done(nil)
	if strings.Contains(buf.String(), "importing image abc") {
		t.Errorf("import output should not stream line-by-line off a terminal, got:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "shop/ui import [0.0s] │ ✓") {
		t.Errorf("a successful import should print a result line, got:\n%s", buf.String())
	}

	resetLiveTerm()
	buf.Reset()
	clk = &clock{t: time.Unix(0, 0)}
	p = newPipe(&buf, "shop", true, clk)
	i = p.Import("ui")
	_, _ = i.Write([]byte("importing image abc\nload error: no space\n"))
	i.Done(errors.New("exit 2"))
	out := buf.String()
	if !strings.Contains(out, "load error: no space") {
		t.Errorf("an import failure should dump its captured output, got:\n%s", out)
	}
	if !strings.Contains(out, "shop/ui import [0.0s] │ ✗") {
		t.Errorf("an import failure should print a ✗ result line, got:\n%s", out)
	}
}

func TestStage_OffTerminalDeployStreamsOnChangeOnly(t *testing.T) {
	t.Cleanup(resetLiveTerm)
	resetLiveTerm()
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "db", false, clk)
	d := p.Deploy()
	d.Start()
	d.SetTail("waiting for health 2 not ready: a, b")
	d.SetTail("waiting for health 2 not ready: a, b")
	d.SetTail("waiting for health 1 not ready: a")
	clk.add(11 * time.Second)
	d.Done(nil)

	out := buf.String()
	if n := strings.Count(out, "db deploy [0.0s] │ waiting for health 2 not ready"); n != 1 {
		t.Errorf("an unchanged deploy status must not reprint (want 1, got %d):\n%s", n, out)
	}
	if !strings.Contains(out, "db deploy [0.0s] │ waiting for health 1 not ready: a") {
		t.Errorf("a changed deploy status should stream, got:\n%s", out)
	}
	if strings.Contains(out, "✓") || strings.Contains(out, "✗") {
		t.Errorf("the deploy stage prints no result line of its own off a terminal, got:\n%s", out)
	}
}
