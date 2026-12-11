package build

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"

	"github.com/motoki317/ksync/internal/config"
)

// Scope defines which paths a watcher observes for one build.
type Scope struct {
	// Roots lists the build inputs the watcher must observe.
	Roots []string

	context string
	matcher *patternmatcher.PatternMatcher
	// Docker reads the Dockerfile and ignore file even when ignore patterns match them.
	exempt map[string]bool
}

// WatchScope follows BuildKit: a Dockerfile-specific ignore file overrides .dockerignore.
// WatchIgnore also suppresses rebuilds without removing inputs from Docker’s context.
func WatchScope(b config.Build) (*Scope, error) {
	s := &Scope{context: b.Context, exempt: map[string]bool{}}
	if len(b.Watch) > 0 {
		s.Roots = append(s.Roots, b.Watch...)
	} else {
		s.Roots = append(s.Roots, b.Context)
	}
	if b.Dockerfile != "" {
		s.Roots = append(s.Roots, b.Dockerfile)
		s.exempt[b.Dockerfile] = true
	}

	// On error, return a usable scope without ignores: extra rebuilds are safer than missed changes.
	patterns, err := dockerignorePatterns(s, b)
	if err != nil {
		return s, err
	}
	patterns = append(patterns, b.WatchIgnore...)
	if len(patterns) == 0 {
		return s, nil
	}
	matcher, err := patternmatcher.New(patterns)
	if err != nil {
		return s, err
	}
	s.matcher = matcher
	return s, nil
}

// Watch the ignore file itself because Docker rereads it on each build.
func dockerignorePatterns(s *Scope, b config.Build) ([]string, error) {
	ignoreFile := filepath.Join(b.Context, ".dockerignore")
	if b.Dockerfile != "" {
		if specific := b.Dockerfile + ".dockerignore"; fileExists(specific) {
			ignoreFile = specific
		}
	}
	f, err := os.Open(ignoreFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	patterns, err := ignorefile.ReadAll(f)
	if err != nil {
		return nil, err
	}
	s.Roots = append(s.Roots, ignoreFile)
	s.exempt[ignoreFile] = true
	return patterns, nil
}

// Ignored reports whether to exclude a path from watching, not from the Docker context.
func (s *Scope) Ignored(path string) bool {
	if s.matcher == nil {
		return false
	}
	path = filepath.Clean(path)
	if s.exempt[path] {
		return false
	}
	rel, ok := s.rel(path)
	if !ok {
		return false
	}
	matched, err := s.matcher.MatchesOrParentMatches(rel)
	return err == nil && matched
}

// SkipDir follows Docker’s directory pruning rule: a negation can restore a descendant.
func (s *Scope) SkipDir(dir string) bool {
	if s.matcher == nil {
		return false
	}
	rel, ok := s.rel(filepath.Clean(dir))
	if !ok || rel == "." {
		return false
	}
	matched, err := s.matcher.MatchesOrParentMatches(rel)
	if err != nil || !matched {
		return false
	}
	if !s.matcher.Exclusions() {
		return true
	}
	prefix := rel + "/"
	for _, p := range s.matcher.Patterns() {
		if p.Exclusion() && strings.HasPrefix(filepath.ToSlash(p.String())+"/", prefix) {
			return false
		}
	}
	return true
}

func (s *Scope) rel(path string) (string, bool) {
	rel, err := filepath.Rel(s.context, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}
