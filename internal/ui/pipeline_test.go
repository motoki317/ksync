package ui

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }
func (c *clock) add(d time.Duration) time.Time {
	c.t = c.t.Add(d)
	return c.t
}

func newPipe(buf *bytes.Buffer, app string, expand bool, clk *clock) *Pipeline {
	return startPipeline(buf, Colors{}, app, expand, clk.now)
}

func TestPipeline_TreeNamesAndOrdersStages(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "ns-system", true, clk)
	p.Deploy()
	p.Import("ns-dashboard")
	p.Build("ns-dashboard")
	p.Build("go-components (5)")

	lines := p.lines('⠹')
	if len(lines) != 5 {
		t.Fatalf("want header + 4 rows, got %d lines: %q", len(lines), lines)
	}
	if !strings.Contains(lines[0], "ns-system") {
		t.Errorf("line 0 should be the app header, got %q", lines[0])
	}
	if !strings.Contains(lines[1], "Build") || !strings.Contains(lines[1], "ns-dashboard") {
		t.Errorf("row 1 should be the first build, got %q", lines[1])
	}
	if !strings.Contains(lines[2], "Build") || !strings.Contains(lines[2], "go-components (5)") {
		t.Errorf("row 2 should be the group build, got %q", lines[2])
	}
	if !strings.Contains(lines[3], "Import") {
		t.Errorf("import must follow builds and precede deploy, got %q", lines)
	}
	if !strings.Contains(lines[4], "Deploy") || !strings.Contains(lines[4], "○") {
		t.Errorf("row 4 should be the pending deploy, got %q", lines[4])
	}
	if !strings.Contains(lines[4], IconDeploy) {
		t.Errorf("deploy row should lead with the deploy icon, got %q", lines[4])
	}
}

func TestPipeline_StageLifecycle(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "ns-system", true, clk)
	d := p.Deploy()
	p.Build("img")

	if row := p.lines('⠹')[2]; !strings.Contains(row, "○") {
		t.Errorf("deploy should start pending, got %q", row)
	}
	d.Start()
	d.SetTail("waiting for health  3 not ready")
	if row := p.lines('⠹')[2]; !strings.Contains(row, "⠹") || !strings.Contains(row, "3 not ready") {
		t.Errorf("running deploy should show the spinner and its tail, got %q", row)
	}
	clk.add(2 * time.Second)
	d.Done(nil)
	if row := p.lines('⠹')[2]; !strings.Contains(row, "✓") || !strings.Contains(row, "2.0s") {
		t.Errorf("done deploy should show ✓ and elapsed, got %q", row)
	}
}

func TestPipeline_DeployOnlyCollapses(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "db", false, clk)
	p.Deploy()

	lines := p.lines('⠼')
	if len(lines) != 1 {
		t.Fatalf("deploy-only app should collapse to one line, got %d: %q", len(lines), lines)
	}
	if !strings.Contains(lines[0], "Deploy") || !strings.Contains(lines[0], "db") {
		t.Errorf("collapsed line should name the deploy and the app, got %q", lines[0])
	}
}

func TestPipeline_ExpandNeverCollapses(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "ns-system", true, clk)
	p.Deploy()
	if lines := p.lines('⠼'); len(lines) != 2 {
		t.Fatalf("expanded pipeline should keep the header even with one stage, got %q", lines)
	}
}

func TestPipeline_NonTTYBuildStreamsThenCommitsDeployLine(t *testing.T) {
	t.Cleanup(resetLiveTerm)
	resetLiveTerm()
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "ns-system", true, clk)
	b := p.Build("img")
	clk.add(time.Second)
	b.Done(nil)
	if !strings.Contains(buf.String(), "ns-system/img build [1.0s] │ ✓") {
		t.Errorf("a build's result line should stream as it finishes, got %q", buf.String())
	}
	d := p.Deploy()
	d.Start()
	clk.add(500 * time.Millisecond)
	d.Done(nil)

	buf.Reset()
	p.Finish(CommitInfo{Summary: "3 applied", Symbol: "✓"})
	out := strings.TrimSpace(buf.String())
	if strings.Contains(out, "\n") {
		t.Errorf("a build app should commit just its deploy line off a terminal, got %q", out)
	}
	for _, want := range []string{"ns-system", IconDeploy, "Deploy", "3 applied", "0.5s"} {
		if !strings.Contains(out, want) {
			t.Errorf("committed deploy line should contain %q, got %q", want, out)
		}
	}
}

func TestPipeline_CommittedTreeKeepsStageTimes(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "ns-system", true, clk)
	d := p.Deploy()
	b := p.Build("img")
	clk.add(80 * time.Second)
	b.Done(nil)
	i := p.Import("img")
	clk.add(8 * time.Second)
	i.Done(nil)
	d.Start()
	clk.add(112 * time.Second)
	d.Done(nil)

	lines := p.committedTree(CommitInfo{Summary: "21 applied", Symbol: "✓"})
	if !strings.HasPrefix(lines[0], "ns-system") || !strings.Contains(lines[0], "3m20s") {
		t.Errorf("header should be the app name with the group total 3m20s, got %q", lines[0])
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, IconBuild) || !strings.Contains(joined, "img") || !strings.Contains(joined, "1m20s") {
		t.Errorf("committed tree should keep the build row with its time, got:\n%s", joined)
	}
	if !strings.Contains(joined, IconImport) || !strings.Contains(joined, "8.0s") {
		t.Errorf("committed tree should keep the import row with its time, got:\n%s", joined)
	}
	if !strings.Contains(joined, "deploy") || !strings.Contains(joined, "21 applied") || !strings.Contains(joined, "1m52s") {
		t.Errorf("committed deploy row should carry the apply summary and its time, got:\n%s", joined)
	}
}

func TestPipeline_CommittedLineCarriesDeployWord(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "db", false, clk)
	d := p.Deploy()
	d.Start()
	clk.add(32 * time.Second)
	d.Done(nil)

	line := p.committedLine(CommitInfo{Summary: "40 applied", Symbol: "✓"})
	if !strings.Contains(line, IconDeploy) || !strings.Contains(line, "Deploy") || !strings.Contains(line, "db") {
		t.Errorf("committed line should lead with the 🚢 icon, the Deploy word, and the app, got %q", line)
	}
	if !strings.Contains(line, "40 applied") || !strings.Contains(line, "32s") {
		t.Errorf("committed line should carry the apply summary and the deploy stage's own time, got %q", line)
	}
}

func TestPipeline_LiveHeaderShowsGroupTotal(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "depot", true, clk)
	p.Deploy()
	p.Build("ui")
	clk.add(12 * time.Second)

	header := p.lines('⠹')[0]
	if !strings.Contains(header, "depot") || !strings.Contains(header, "12s") {
		t.Errorf("live header should show the app and its running group total, got %q", header)
	}
}

func TestPipeline_OverrideOnlyDeployCollapses(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "shop", true, clk)
	d := p.Deploy()

	if got := p.lines('⠼'); len(got) != 2 {
		t.Fatalf("a pending deploy-only build app keeps its header row, got %q", got)
	}
	d.Start()
	if got := p.lines('⠼'); len(got) != 1 {
		t.Fatalf("a running lone deploy must collapse before completion, got %q", got)
	}
	clk.add(37 * time.Second)
	d.Done(nil)
	if got := p.lines('⠼'); len(got) != 1 {
		t.Fatalf("a started deploy-only build app collapses to one line, got %q", got)
	}
	if p.hasBuildStages() {
		t.Errorf("an app that only deployed should report no build stages")
	}
	line := p.committedLine(CommitInfo{Summary: "6 applied", Symbol: "✓"})
	if !strings.Contains(line, "Deploy") || !strings.Contains(line, "shop") || !strings.Contains(line, "6 applied") {
		t.Errorf("override-only app should commit as a single Deploy line, got %q", line)
	}
}

func TestPipeline_FailureShowsCapturedOutput(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "ns-system", true, clk)
	b := p.Build("img")
	_, _ = b.Write([]byte("step 1/3\nERROR: it broke\n"))
	b.Done(errors.New("exit 1"))

	out := buf.String()
	if !strings.Contains(out, "ERROR: it broke") {
		t.Errorf("failure should stream the captured output, got %q", out)
	}
	if !strings.Contains(out, "ns-system/img build [0.0s] │") {
		t.Errorf("streamed lines should be app/label/phase-prefixed, got %q", out)
	}
}

func TestPipeline_RecapOffTerminal(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "shop", true, clk)
	d := p.Deploy()
	b := p.Build("ui")
	clk.add(30 * time.Second)
	b.Done(nil)
	d.Start()
	clk.add(10 * time.Second)
	d.Done(nil)

	line, total, ok := p.Recap(CommitInfo{Summary: "5 applied", Symbol: "✓"})
	if !ok {
		t.Fatal("Recap should report off a terminal")
	}
	if total != 40*time.Second {
		t.Errorf("total should be the group span (build start → deploy end = 40s), got %s", total)
	}
	for _, want := range []string{"shop", "ui", "5 applied"} {
		if !strings.Contains(line, want) {
			t.Errorf("recap line should contain %q, got %q", want, line)
		}
	}
}

func TestPipeline_RecapSilentOnTerminal(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "shop", true, clk)
	p.tty = true
	if _, _, ok := p.Recap(CommitInfo{}); ok {
		t.Error("Recap should be a no-op on a terminal")
	}
}

func TestStage_WriteTailsLatestLine(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	var buf bytes.Buffer
	p := newPipe(&buf, "ns-system", true, clk)
	p.tty = true
	b := p.Build("img")
	_, _ = b.Write([]byte("pulling base\rexporting layers"))

	if row := p.lines('⠹')[1]; !strings.Contains(row, "exporting layers") {
		t.Errorf("running build row should tail the latest output line, got %q", row)
	}
}

func TestPipeline_OneLineOmitsTotalForSingleFinishedStage(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	p := newPipe(&bytes.Buffer{}, "shop", true, clk)
	p.Deploy()
	build := p.Build("api")
	clk.add(5 * time.Second)
	build.Done(nil)
	if got := p.oneLine(CommitInfo{}); strings.Count(got, "5.0s") != 1 {
		t.Errorf("a single finished stage must show its elapsed time exactly once, got %q", got)
	}
}

func TestGroupSpan_OverlappingBuilds(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	p := newPipe(&bytes.Buffer{}, "shop", true, clk)
	a := p.Build("api")
	clk.add(2 * time.Second)
	b := p.Build("web")
	clk.add(5 * time.Second)
	a.Done(nil)
	clk.add(3 * time.Second)
	b.Done(nil)
	if got := groupSpan([]*Stage{a, b}, clk.now()); got != 10*time.Second {
		t.Errorf("group total must measure wall-clock time, not sum overlapping stages: got %s, want 10s", got)
	}
}
