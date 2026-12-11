package ui

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Pair each stage icon with its kind in text so the icon is not the only signal.
const (
	IconBuild  = "🔨"
	IconImport = "📦"
	IconDeploy = "🚢"
)

const (
	phaseBuild = iota
	phaseImport
	phaseDeploy
)

type stageState int

const (
	statePending stageState = iota
	stateRunning
	stateDone
	stateFailed
)

// Stage tracks one build batch, import, or deploy and accepts command output.
// Builds and imports start running. A deploy stays pending until Start.
type Stage struct {
	pipe  *Pipeline
	icon  string
	kind  string
	phase int
	label string

	mu      sync.Mutex
	state   stageState
	start   time.Time
	end     time.Time
	tail    string
	buf     bytes.Buffer
	partial []byte
}

// Start begins a pending deploy and leaves an already running stage alone.
func (s *Stage) Start() {
	s.mu.Lock()
	if s.state == statePending {
		s.state = stateRunning
		s.start = s.pipe.now()
	}
	s.mu.Unlock()
	s.pipe.refresh()
}

// SetTail updates the live row. Off a terminal it prints only changed, nonempty detail.
func (s *Stage) SetTail(line string) {
	s.mu.Lock()
	changed := line != s.tail
	s.tail = line
	start := s.start
	s.mu.Unlock()
	if changed && line != "" && !s.pipe.tty {
		el := s.pipe.now().Sub(start)
		liveTerm.line(SectionPipeline, s.pipe.w, s.streamPrefix(el)+line+"\n")
	}
}

// SetTailQuiet updates the live row without printing transient changes such as countdowns off a terminal.
func (s *Stage) SetTailQuiet(line string) {
	s.mu.Lock()
	s.tail = line
	s.mu.Unlock()
}

// Event writes a permanent notice on terminals and in logs. The caller deduplicates repeated failures.
func (s *Stage) Event(symbol, text string) {
	var line string
	if s.pipe.tty {
		line = symbol + " " + s.pipe.c.Bold(s.pipe.app) + "  " + text + "\n"
	} else {
		s.mu.Lock()
		start := s.start
		s.mu.Unlock()
		line = s.streamPrefix(s.pipe.now().Sub(start)) + text + "\n"
	}
	liveTerm.line(SectionPipeline, s.pipe.w, line)
}

func (s *Stage) getState() stageState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Write tails command output on a terminal and saves it for failures.
// Off a terminal, builds stream complete lines and imports buffer their output.
func (s *Stage) Write(p []byte) (int, error) {
	if !s.pipe.tty {
		return s.writeOff(p)
	}
	s.mu.Lock()
	s.buf.Write(p)
	s.mu.Unlock()
	if line := lastNonEmptyLine(p); line != "" {
		s.SetTail(sanitizeLine(line))
	}
	return len(p), nil
}

func (s *Stage) writeOff(p []byte) (int, error) {
	if s.phase == phaseImport {
		// One loader command tees output to several apps. Streaming it here would repeat each line per app.
		s.mu.Lock()
		s.buf.Write(p)
		s.mu.Unlock()
		return len(p), nil
	}
	s.mu.Lock()
	s.partial = append(s.partial, p...)
	lines := s.takeLines()
	start := s.start
	s.mu.Unlock()
	if len(lines) > 0 {
		el := s.pipe.now().Sub(start)
		for _, line := range lines {
			s.emitLine(line, el)
		}
	}
	return len(p), nil
}

// Caller holds s.mu.
func (s *Stage) takeLines() []string {
	var lines []string
	for {
		i := bytes.IndexByte(s.partial, '\n')
		if i < 0 {
			break
		}
		lines = append(lines, string(s.partial[:i]))
		s.partial = s.partial[i+1:]
	}
	if len(s.partial) == 0 {
		s.partial = nil // release the empty slice's backing array
	}
	return lines
}

// Call without s.mu: the console renderer takes stage locks.
func (s *Stage) emitLine(line string, elapsed time.Duration) {
	if line = streamClean(line); line == "" {
		return
	}
	liveTerm.line(SectionPipeline, s.pipe.w, s.streamPrefix(elapsed)+line+"\n")
}

func (s *Stage) streamPrefix(elapsed time.Duration) string {
	name := s.pipe.app
	if s.label != "" && s.label != s.pipe.app {
		name += "/" + s.label
	}
	return name + " " + strings.ToLower(s.kind) + " [" + Elapsed(s.pipe.c, elapsed) + "] " + s.pipe.c.Dim("│") + " "
}

// Done records the result and elapsed time, showing captured output on failure.
// Off a terminal, Finish reports deploy results and Done reports build and import results.
func (s *Stage) Done(err error) {
	s.mu.Lock()
	s.end = s.pipe.now()
	if s.state == statePending {
		s.start = s.end
	}
	if err != nil {
		s.state = stateFailed
	} else {
		s.state = stateDone
	}
	elapsed := s.end.Sub(s.start)
	out := strings.TrimRight(s.buf.String(), "\n")
	partial := string(s.partial)
	s.partial = nil
	s.mu.Unlock()

	if !s.pipe.tty {
		s.doneOff(err, elapsed, out, partial)
		return
	}
	if err != nil && out != "" {
		liveTerm.line(SectionPipeline, s.pipe.w, fmt.Sprintf("%s\n%s\n", s.pipe.c.Dim("─── "+s.heading()+" output ───"), out))
	}
	s.pipe.refresh()
}

func (s *Stage) doneOff(err error, elapsed time.Duration, out, partial string) {
	if s.phase == phaseDeploy {
		return
	}
	s.emitLine(partial, elapsed)
	if err != nil && out != "" {
		liveTerm.line(SectionPipeline, s.pipe.w, fmt.Sprintf("%s\n%s\n", s.pipe.c.Dim("─── "+s.heading()+" output ───"), out))
	}
	mark := "✓"
	if err != nil {
		mark = "✗"
	}
	liveTerm.line(SectionPipeline, s.pipe.w, s.streamPrefix(elapsed)+mark+"\n")
}

func (s *Stage) heading() string {
	if s.label == "" {
		return s.kind + " " + s.pipe.app
	}
	return s.kind + " " + s.pipe.app + "/" + s.label
}

// Pipeline groups one app's build, import, and deploy stages.
type Pipeline struct {
	w      io.Writer
	c      Colors
	app    string
	expand bool
	tty    bool
	now    func() time.Time

	mu     sync.Mutex
	stages []*Stage
	deploy *Stage
}

// StartPipeline animates progress on a terminal and streams build output elsewhere.
// Set expand for apps with builds to show their pending deploy under the header.
func StartPipeline(w io.Writer, c Colors, app string, expand bool) *Pipeline {
	return startPipeline(w, c, app, expand, time.Now)
}

func startPipeline(w io.Writer, c Colors, app string, expand bool, now func() time.Time) *Pipeline {
	p := &Pipeline{w: w, c: c, app: app, expand: expand, now: now}
	p.tty = isLive(w, c)
	if p.tty {
		fd := int(w.(*os.File).Fd())
		liveTerm.addItem(w, func() int { return cols(fd) }, func() int { return rows(fd) }, p)
	}
	return p
}

func (p *Pipeline) add(s *Stage) *Stage {
	p.mu.Lock()
	p.stages = append(p.stages, s)
	p.mu.Unlock()
	p.refresh()
	return s
}

// Build starts a stage named for its build batch.
func (p *Pipeline) Build(label string) *Stage {
	return p.add(&Stage{pipe: p, icon: IconBuild, kind: "Build", phase: phaseBuild, label: label, state: stateRunning, start: p.now()})
}

// Import starts the cluster load stage for the named build batch.
func (p *Pipeline) Import(label string) *Stage {
	return p.add(&Stage{pipe: p, icon: IconImport, kind: "Import", phase: phaseImport, label: label, state: stateRunning, start: p.now()})
}

// Deploy returns the same stage on every call. It starts pending.
func (p *Pipeline) Deploy() *Stage {
	p.mu.Lock()
	if p.deploy == nil {
		p.deploy = &Stage{pipe: p, icon: IconDeploy, kind: "Deploy", phase: phaseDeploy, state: statePending}
		p.stages = append(p.stages, p.deploy)
	}
	d := p.deploy
	p.mu.Unlock()
	p.refresh()
	return d
}

// CommitInfo supplies the apply summary, health symbol, diagnostic lines above the
// summary, and app name width for aligned deploy lines.
type CommitInfo struct {
	Summary string
	Symbol  string
	Above   []string
	NameW   int
}

// Finish commits the stage tree on a terminal if the app built. Otherwise it commits just the deploy line.
func (p *Pipeline) Finish(info CommitInfo) {
	block := p.committed(info)
	if p.tty {
		liveTerm.finishItem(p, block)
		return
	}
	liveTerm.line(SectionPipeline, p.w, block)
}

// Discard removes the live group without committing a summary. It does nothing off a terminal.
func (p *Pipeline) Discard() {
	if p.tty {
		liveTerm.finishItem(p, "")
	}
}

func (p *Pipeline) committed(info CommitInfo) string {
	lines := append([]string{}, info.Above...)
	if p.hasBuildStages() && p.tty {
		lines = append(lines, p.committedTree(info)...)
	} else {
		lines = append(lines, p.committedLine(info))
	}
	return strings.Join(lines, "\n") + "\n"
}

func (p *Pipeline) oneLine(info CommitInfo) string {
	p.mu.Lock()
	stages := make([]*Stage, len(p.stages))
	copy(stages, p.stages)
	p.mu.Unlock()
	sort.SliceStable(stages, func(i, j int) bool { return stages[i].phase < stages[j].phase })

	sym := info.Symbol
	if sym == "" {
		sym = p.c.Green("✓")
	}
	var segs []string
	for _, s := range stages {
		s.mu.Lock()
		pending := s.state == statePending
		elapsed := s.end.Sub(s.start)
		s.mu.Unlock()
		if pending {
			continue
		}
		seg := s.icon
		if s.phase == phaseDeploy {
			if info.Summary != "" {
				seg += " " + info.Summary
			}
		} else if s.label != "" {
			seg += " " + s.label
		}
		seg += " " + Elapsed(p.c, elapsed)
		segs = append(segs, seg)
	}
	line := sym + " " + p.c.Bold(p.app)
	if len(segs) > 0 {
		line += "  " + strings.Join(segs, p.c.Dim(" · "))
	}
	if len(segs) > 1 {
		if d := groupSpan(stages, p.now()); d > 0 {
			line += "  " + Elapsed(p.c, d)
		}
	}
	return line
}

func (p *Pipeline) committedTree(info CommitInfo) []string {
	p.mu.Lock()
	stages := make([]*Stage, len(p.stages))
	copy(stages, p.stages)
	p.mu.Unlock()
	sort.SliceStable(stages, func(i, j int) bool { return stages[i].phase < stages[j].phase })

	labelW := 0
	for _, s := range stages {
		if w := displayWidth(committedLabel(s)); w > labelW {
			labelW = w
		}
	}
	out := make([]string, 0, len(stages)+1)
	header := p.c.Bold(p.app)
	if d := groupSpan(stages, p.now()); d > 0 {
		header += "  " + Elapsed(p.c, d)
	}
	out = append(out, header)
	for _, s := range stages {
		out = append(out, p.committedRow(s, info, labelW))
	}
	return out
}

func (p *Pipeline) committedRow(s *Stage, info CommitInfo, labelW int) string {
	s.mu.Lock()
	failed := s.state == stateFailed
	elapsed := s.end.Sub(s.start)
	s.mu.Unlock()

	sym := p.c.Green("✓")
	if failed {
		sym = p.c.Red("✗")
	}
	meta := Elapsed(p.c, elapsed)
	if s.phase == phaseDeploy {
		if info.Symbol != "" {
			sym = info.Symbol
		}
		if info.Summary != "" {
			meta = info.Summary + "  " + meta
		}
	}
	label := committedLabel(s)
	label += strings.Repeat(" ", labelW-displayWidth(label))
	return strings.TrimRight(fmt.Sprintf("    %s %s %s  %s", sym, s.icon, label, meta), " ")
}

func committedLabel(s *Stage) string {
	if s.phase == phaseDeploy {
		return "deploy"
	}
	return s.label
}

func (p *Pipeline) committedLine(info CommitInfo) string {
	var elapsed time.Duration
	if p.deploy != nil {
		p.deploy.mu.Lock()
		if p.deploy.end.After(p.deploy.start) {
			elapsed = p.deploy.end.Sub(p.deploy.start)
		}
		p.deploy.mu.Unlock()
	}
	return DeployLine(p.c, p.app, "Deploy", info.Summary, info.Symbol, elapsed, info.NameW)
}

// DeployLine aligns app names to nameW. Empty kind and summary and zero elapsed are omitted.
// An empty symbol defaults to a check mark.
func DeployLine(c Colors, app, kind, summary, symbol string, elapsed time.Duration, nameW int) string {
	if symbol == "" {
		symbol = c.Green("✓")
	}
	line := fmt.Sprintf("%s %s", symbol, IconDeploy)
	if kind != "" {
		line += " " + kind
	}
	name := c.Bold(app)
	if pad := nameW - displayWidth(app); pad > 0 {
		name += strings.Repeat(" ", pad)
	}
	line += " " + name
	if summary != "" {
		line += "  " + summary
	}
	if elapsed > 0 {
		line += "  " + Elapsed(c, elapsed)
	}
	return line
}

func (p *Pipeline) refresh() {
	if p.tty {
		liveTerm.refresh()
	}
}

// Pass a snapshot of the stage list. Each stage's lock protects its timestamps and state.
func groupSpan(stages []*Stage, now time.Time) time.Duration {
	var start, end time.Time
	running := false
	for _, s := range stages {
		s.mu.Lock()
		st, en, state := s.start, s.end, s.state
		s.mu.Unlock()
		if state == statePending {
			continue
		}
		if start.IsZero() || st.Before(start) {
			start = st
		}
		if state == stateRunning {
			running = true
		} else if en.After(end) {
			end = en
		}
	}
	if start.IsZero() {
		return 0
	}
	if running || end.Before(start) {
		end = now
	}
	return end.Sub(start)
}

func (p *Pipeline) hasBuildStages() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.stages {
		if s.phase != phaseDeploy {
			return true
		}
	}
	return false
}

// The ticker reads the stage list under the pipeline lock and each stage's state under its own lock.
func (p *Pipeline) lines(frame rune) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	stages := make([]*Stage, len(p.stages))
	copy(stages, p.stages)
	sort.SliceStable(stages, func(i, j int) bool { return stages[i].phase < stages[j].phase })

	if len(stages) == 1 && stages[0].phase == phaseDeploy {
		if !p.expand || stages[0].getState() != statePending {
			return []string{p.collapsedLine(stages[0], frame)}
		}
	}

	labelW := 0
	for _, s := range stages {
		if w := displayWidth(s.label); w > labelW {
			labelW = w
		}
	}
	out := make([]string, 0, len(stages)+1)
	header := fmt.Sprintf("%s %s", p.c.Cyan(string(frame)), p.c.Bold(p.app))
	if d := groupSpan(stages, p.now()); d > 0 {
		header += "  " + Elapsed(p.c, d)
	}
	out = append(out, header)
	for _, s := range stages {
		out = append(out, p.stageRow(s, frame, labelW))
	}
	return out
}

func (p *Pipeline) stageRow(s *Stage, frame rune, labelW int) string {
	sym, meta := p.stageParts(s, frame)
	label := s.label + strings.Repeat(" ", labelW-displayWidth(s.label))
	row := fmt.Sprintf("    %s %s %-6s  %s", sym, s.icon, s.kind, label)
	if meta != "" {
		row += "  " + meta
	}
	return strings.TrimRight(row, " ")
}

func (p *Pipeline) collapsedLine(s *Stage, frame rune) string {
	sym, meta := p.stageParts(s, frame)
	line := fmt.Sprintf("%s %s %s %s", sym, s.icon, s.kind, p.c.Bold(p.app))
	if meta != "" {
		line += "  " + meta
	}
	return line
}

// Recap returns the summary and wall-clock time off a terminal. Call after Finish.
// On a terminal, the committed rows already show the timings and ok is false.
func (p *Pipeline) Recap(info CommitInfo) (line string, total time.Duration, ok bool) {
	if p.tty {
		return "", 0, false
	}
	p.mu.Lock()
	stages := make([]*Stage, len(p.stages))
	copy(stages, p.stages)
	p.mu.Unlock()
	if p.hasBuildStages() {
		return p.oneLine(info), groupSpan(stages, p.now()), true
	}
	return p.committedLine(info), groupSpan(stages, p.now()), true
}

func (p *Pipeline) stageParts(s *Stage, frame rune) (sym, meta string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.state {
	case statePending:
		return p.c.Dim("○"), ""
	case stateRunning:
		meta = Elapsed(p.c, p.now().Sub(s.start))
		if s.tail != "" {
			meta = p.c.Dim(s.tail) + "  " + meta
		}
		return p.c.Cyan(string(frame)), meta
	case stateFailed:
		return p.c.Red("✗"), Elapsed(p.c, s.end.Sub(s.start))
	default:
		return p.c.Green("✓"), Elapsed(p.c, s.end.Sub(s.start))
	}
}
