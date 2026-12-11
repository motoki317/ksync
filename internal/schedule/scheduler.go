// Package schedule coalesces changes and schedules runs and retries.
// Callers supply events and time. A Scheduler is not safe for concurrent use.
package schedule

import "time"

// Needs must form a DAG. Config validation checks this before scheduling.
type App struct {
	Name  string
	Needs []string
}

type Options struct {
	// Debounce starts at the last change.
	Debounce time.Duration
	// A nonpositive MaxParallel means no limit.
	MaxParallel int
	// RetryBase is the first retry delay. Later delays double up to RetryMax or the hard ceiling.
	RetryBase time.Duration
	RetryMax  time.Duration
}

type appState struct {
	needs    []string
	dirty    bool
	deadline time.Time
	running  bool
	attempts int
}

type Scheduler struct {
	opts     Options
	order    []string
	apps     map[string]*appState
	running  int
	extBlock func(name string) bool
}

func New(opts Options, apps []App) *Scheduler {
	s := &Scheduler{opts: opts, apps: make(map[string]*appState, len(apps))}
	for _, a := range apps {
		s.order = append(s.order, a.Name)
		s.apps[a.Name] = &appState{needs: a.Needs}
	}
	return s
}

// StartDue and NextDeadline call fn synchronously, so it can read caller-owned state. Nil clears it.
func (s *Scheduler) SetExternalBlock(fn func(name string) bool) { s.extBlock = fn }

func (s *Scheduler) externallyBlocked(name string) bool {
	return s.extBlock != nil && s.extBlock(name)
}

// Each edit restarts the debounce period and resets backoff because the failed input has changed.
func (s *Scheduler) MarkDirty(name string, now time.Time) {
	st, ok := s.apps[name]
	if !ok {
		return
	}
	st.dirty = true
	st.deadline = now.Add(s.opts.Debounce)
	st.attempts = 0
}

// StartDue starts eligible apps in declaration order. Match each start with a Finish.
// Poll again after changes, completions, external gate changes, and deadline expiry.
func (s *Scheduler) StartDue(now time.Time) []string {
	var started []string
	for _, name := range s.order {
		if s.opts.MaxParallel > 0 && s.running >= s.opts.MaxParallel {
			break
		}
		st := s.apps[name]
		if !st.dirty || st.running || now.Before(st.deadline) || s.blocked(st) || s.externallyBlocked(name) {
			continue
		}
		st.dirty = false
		st.running = true
		s.running++
		started = append(started, name)
	}
	return started
}

func (s *Scheduler) blocked(st *appState) bool {
	for _, dep := range st.needs {
		if ds, ok := s.apps[dep]; ok && (ds.dirty || ds.running) {
			return true
		}
	}
	return false
}

// Finish returns (0, 0) on success or the attempt count and retry delay on failure.
// An edit during a failed run keeps its earlier deadline.
func (s *Scheduler) Finish(name string, ok bool, now time.Time) (attempts int, retryIn time.Duration) {
	st, found := s.apps[name]
	if !found || !st.running {
		return 0, 0
	}
	st.running = false
	s.running--
	if ok {
		st.attempts = 0
		return 0, 0
	}
	st.attempts++
	retryIn = s.retryDelay(st.attempts)
	deadline := now.Add(retryIn)
	if !st.dirty || deadline.Before(st.deadline) {
		st.deadline = deadline
	}
	st.dirty = true
	return st.attempts, retryIn
}

const hardBackoffCeiling = 24 * time.Hour

func (s *Scheduler) retryDelay(attempts int) time.Duration {
	max := s.opts.RetryMax
	if max <= 0 || max > hardBackoffCeiling {
		max = hardBackoffCeiling
	}
	d := s.opts.RetryBase
	for i := 1; i < attempts; i++ {
		d *= 2
		if d >= max {
			return max
		}
	}
	return min(d, max)
}

// NextDeadline skips running and blocked apps. Only an event clears a block,
// so waking on a blocked app's past deadline would spin.
func (s *Scheduler) NextDeadline() (time.Time, bool) {
	var earliest time.Time
	found := false
	for _, name := range s.order {
		st := s.apps[name]
		if !st.dirty || st.running || s.blocked(st) || s.externallyBlocked(name) {
			continue
		}
		if !found || st.deadline.Before(earliest) {
			earliest = st.deadline
			found = true
		}
	}
	return earliest, found
}

func (s *Scheduler) Running(name string) bool {
	st, ok := s.apps[name]
	return ok && st.running
}

// Idle means no app is dirty or running.
func (s *Scheduler) Idle() bool {
	if s.running > 0 {
		return false
	}
	for _, st := range s.apps {
		if st.dirty {
			return false
		}
	}
	return true
}
