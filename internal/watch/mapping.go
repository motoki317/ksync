package watch

import (
	"path/filepath"
	"strings"
)

// AppRoots lists an app's own directory and any additional paths that affect it.
type AppRoots struct {
	App   string
	Roots []string
	// Ignore filters changes for this entry only. Nil ignores nothing.
	Ignore func(path string) bool
}

type Mapping struct {
	apps []AppRoots
}

// NewMapping cleans roots. Pass changed paths in the same form (absolute or relative).
func NewMapping(apps []AppRoots) *Mapping {
	cleaned := make([]AppRoots, len(apps))
	for i, a := range apps {
		roots := make([]string, len(a.Roots))
		for j, r := range a.Roots {
			roots[j] = filepath.Clean(r)
		}
		cleaned[i] = AppRoots{App: a.App, Roots: roots, Ignore: a.Ignore}
	}
	return &Mapping{apps: cleaned}
}

// AffectedBy returns one name per matching entry, in declaration order.
func (m *Mapping) AffectedBy(path string) []string {
	path = filepath.Clean(path)
	var affected []string
	for _, a := range m.apps {
		if a.Ignore != nil && a.Ignore(path) {
			continue
		}
		for _, root := range a.Roots {
			if path == root || isBelow(root, path) {
				affected = append(affected, a.App)
				break
			}
		}
	}
	return affected
}

func isBelow(root, path string) bool {
	return strings.HasPrefix(path, root+string(filepath.Separator))
}
