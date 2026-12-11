package watch

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fsnotify/fsnotify"
)

// Skip prunes directories to save watch descriptors on macOS. Nil watches all subdirectories.
type Root struct {
	Path string
	Skip func(dir string) bool
}

// fsnotify watches individual directories, so Watcher registers existing and newly created subdirectories.
type Watcher struct {
	fsw *fsnotify.Watcher

	mu    sync.Mutex
	roots []Root

	// Events omits editor and VCS noise. Closure of either output signals the watcher has stopped.
	Events chan string
	// Errors reports watch failures without stopping active syncs.
	Errors chan error
}

func NewWatcher(roots []Root) (*Watcher, error) {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &Watcher{fsw: fsw, Events: make(chan string, 256), Errors: make(chan error, 1)}
	if err := w.SetRoots(roots); err != nil {
		_ = fsw.Close()
		return nil, err
	}
	go w.run()
	return w, nil
}

// SetRoots skips missing paths until a later call. Old watches stay registered
// because Mapping filters events against the current roots.
func (w *Watcher) SetRoots(roots []Root) error {
	w.mu.Lock()
	w.roots = roots
	w.mu.Unlock()
	var firstErr error
	for _, r := range roots {
		if err := w.add(r.Path); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Watch a file's parent so replacements are visible. Mapping filters sibling events.
func (w *Watcher) add(root string) error {
	st, err := os.Stat(root)
	if err != nil {
		return nil
	}
	if !st.IsDir() {
		return w.fsw.Add(filepath.Dir(root))
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if d.Name() == ".git" {
			return fs.SkipDir
		}
		if p != root && w.skippable(p) {
			return fs.SkipDir
		}
		return w.fsw.Add(p)
	})
}

func (w *Watcher) skippable(dir string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	covered := false
	for _, r := range w.roots {
		if dir != r.Path && !isBelow(r.Path, dir) {
			continue
		}
		if r.Skip == nil || !r.Skip(dir) {
			return false
		}
		covered = true
	}
	return covered
}

func (w *Watcher) Close() error {
	return w.fsw.Close()
}

func (w *Watcher) run() {
	for {
		select {
		case ev, ok := <-w.fsw.Events:
			if !ok {
				close(w.Events)
				return
			}
			// Chmod alone changes no content. On macOS an mtime update can pair Chmod with Write.
			if ev.Op == fsnotify.Chmod || Ignored(ev.Name) {
				continue
			}
			if ev.Op&fsnotify.Create != 0 {
				if st, err := os.Stat(ev.Name); err == nil && st.IsDir() && !w.skippable(ev.Name) {
					_ = w.add(ev.Name)
				}
			}
			w.Events <- ev.Name
		case err, ok := <-w.fsw.Errors:
			if !ok {
				close(w.Errors)
				return
			}
			w.Errors <- err
		}
	}
}

func Ignored(path string) bool {
	for _, seg := range strings.Split(path, string(filepath.Separator)) {
		if seg == ".git" {
			return true
		}
	}
	base := filepath.Base(path)
	switch {
	case strings.HasSuffix(base, "~"), // backup files
		strings.HasSuffix(base, ".swp"), strings.HasSuffix(base, ".swx"), // vim swap
		strings.HasPrefix(base, ".#"), // emacs locks
		base == "4913":                // vim's write-permission probe
		return true
	}
	return false
}
