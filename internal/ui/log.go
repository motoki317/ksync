package ui

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
)

type Options struct {
	// Writer defaults to os.Stderr.
	Writer io.Writer
	// Verbosity is the highest Info level shown. Level 0 shows status, higher levels include tracing.
	Verbosity int
	// Quiet suppresses Info at every level and keeps errors other than benign discovery notices.
	Quiet bool
	// Clock supplies timestamps and defaults to time.Now.
	Clock func() time.Time
}

// New returns a logger that writes one timestamped line per record.
func New(opts Options) logr.Logger {
	w := opts.Writer
	if w == nil {
		w = os.Stderr
	}
	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}
	return logr.New(&sink{
		w:         w,
		colors:    NewColors(w),
		verbosity: opts.Verbosity,
		quiet:     opts.Quiet,
		clock:     clock,
	})
}

type sink struct {
	w         io.Writer
	colors    Colors
	verbosity int
	quiet     bool
	clock     func() time.Time
	name      string
	values    []any
}

func (s *sink) Init(logr.RuntimeInfo) {}

// logr checks Enabled for Info, but Error bypasses it.
func (s *sink) Enabled(level int) bool {
	if s.quiet {
		return false
	}
	return level <= s.verbosity
}

func (s *sink) Info(_ int, msg string, kv ...any) {
	s.write(s.colors.Cyan("•"), msg, kv, false)
}

func (s *sink) Error(err error, msg string, kv ...any) {
	// gitops-engine logs partial discovery as an error but continues with the groups it found.
	if s.quiet && isBenignEngineNotice(msg) {
		return
	}
	if err != nil {
		kv = append(kv, "error", err.Error())
	}
	s.write(s.colors.Red("✗"), msg, kv, true)
}

var benignEngineNotices = []string{
	"Partial success when performing preferred resource discovery",
}

func isBenignEngineNotice(msg string) bool {
	for _, p := range benignEngineNotices {
		if strings.HasPrefix(msg, p) {
			return true
		}
	}
	return false
}

func (s *sink) write(symbol, msg string, kv []any, isError bool) {
	var b strings.Builder
	b.WriteString(s.colors.Dim(s.clock().Format("15:04:05")))
	b.WriteByte(' ')
	b.WriteString(symbol)
	b.WriteByte(' ')
	if isError {
		b.WriteString(s.colors.Red(msg))
	} else {
		b.WriteString(s.colors.Bold(msg))
	}
	if tail := s.formatPairs(kv); tail != "" {
		b.WriteString("  ")
		b.WriteString(s.colors.Dim(tail))
	}
	b.WriteByte('\n')

	// All sinks and command output share the console lock so records cannot interleave with repaints.
	liveTerm.line(SectionLog, s.w, b.String())
}

func (s *sink) formatPairs(kv []any) string {
	pairs := map[string]string{}
	var order []string
	add := func(list []any) {
		for i := 0; i+1 < len(list); i += 2 {
			key := fmt.Sprint(list[i])
			if _, seen := pairs[key]; !seen {
				order = append(order, key)
			}
			pairs[key] = quoteValue(list[i+1])
		}
	}
	add(s.values)
	add(kv)
	if s.name != "" {
		if _, seen := pairs["logger"]; !seen {
			order = append(order, "logger")
		}
		pairs["logger"] = s.name
	}
	sort.Strings(order)

	var parts []string
	for _, k := range order {
		parts = append(parts, k+"="+pairs[k])
	}
	return strings.Join(parts, " ")
}

func quoteValue(v any) string {
	s := fmt.Sprint(v)
	if s == "" || strings.ContainsAny(s, " \t\"") {
		return fmt.Sprintf("%q", s)
	}
	return s
}

func (s *sink) WithValues(kv ...any) logr.LogSink {
	c := *s
	c.values = append(append([]any{}, s.values...), kv...)
	return &c
}

func (s *sink) WithName(name string) logr.LogSink {
	c := *s
	if c.name != "" {
		c.name += "." + name
	} else {
		c.name = name
	}
	return &c
}
