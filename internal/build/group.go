package build

import "sync"

// Share one GroupGate across concurrent builds. Its zero value serializes commands
// within each named group because a bulk command can race on its own shared files.
type GroupGate struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// Run returns fn’s error unchanged. Ungrouped and parallel builds bypass the gate,
// and different groups never wait on the same lock.
func (g *GroupGate) Run(group string, parallel bool, fn func() error) error {
	if group == "" || parallel {
		return fn()
	}
	m := g.lockFor(group)
	m.Lock()
	defer m.Unlock()
	return fn()
}

func (g *GroupGate) lockFor(group string) *sync.Mutex {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.locks == nil {
		g.locks = make(map[string]*sync.Mutex)
	}
	m := g.locks[group]
	if m == nil {
		m = &sync.Mutex{}
		g.locks[group] = m
	}
	return m
}
