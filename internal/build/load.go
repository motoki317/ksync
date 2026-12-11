package build

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

// Share one Loader across parallel builds. Loads must not overlap: k3d imports
// stage and clean up files on the same tools node and can silently lose images.
type Loader struct {
	// Command runs via sh -c and must load all newline-separated refs in $KSYNC_IMAGES.
	// $KSYNC_IMAGE holds the first ref. A shared daemon needs no command.
	Command string
	// KubeContext sets $KSYNC_CONTEXT for the load command. If empty, no entry is added.
	KubeContext string
	// Exec defaults to running real processes.
	Exec ExecFunc

	mu      sync.Mutex // guards loading + queue
	loading bool
	queue   []*pendingLoad
}

type pendingLoad struct {
	refs   []string
	out    io.Writer
	result chan error
}

// Load batches queued refs and returns each wave’s result to its waiters. Use contexts
// with the same lifetime: cancelling the owner can abort another caller’s queued load.
func (l *Loader) Load(ctx context.Context, out io.Writer, refs []string) error {
	if l.Command == "" || len(refs) == 0 {
		return nil
	}
	l.mu.Lock()
	if l.loading {
		p := &pendingLoad{refs: refs, out: out, result: make(chan error, 1)}
		l.queue = append(l.queue, p)
		l.mu.Unlock()
		return <-p.result
	}
	l.loading = true
	l.mu.Unlock()

	// Only the slot owner runs commands. Keep the slot until the queue is empty.
	err := l.run(ctx, out, refs)
	for {
		l.mu.Lock()
		wave := l.queue
		l.queue = nil
		if len(wave) == 0 {
			l.loading = false
			l.mu.Unlock()
			return err
		}
		l.mu.Unlock()
		waveErr := l.run(ctx, multiOut(wave), batchRefs(wave))
		for _, p := range wave {
			p.result <- waveErr
		}
	}
}

func (l *Loader) run(ctx context.Context, out io.Writer, refs []string) error {
	execFn := l.Exec
	if execFn == nil {
		execFn = runProcess
	}
	if out == nil {
		out = os.Stderr
	}
	env := withContext(l.KubeContext,
		"KSYNC_IMAGE="+refs[0],
		"KSYNC_IMAGES="+strings.Join(refs, "\n"),
	)
	if err := execFn(ctx, "", env, []string{"sh", "-c", l.Command}, out, out); err != nil {
		return fmt.Errorf("loading %s into the cluster: %w", strings.Join(refs, ", "), err)
	}
	return nil
}

func batchRefs(wave []*pendingLoad) []string {
	seen := make(map[string]bool)
	var refs []string
	for _, p := range wave {
		for _, r := range p.refs {
			if !seen[r] {
				seen[r] = true
				refs = append(refs, r)
			}
		}
	}
	return refs
}

func multiOut(wave []*pendingLoad) io.Writer {
	outs := make([]io.Writer, 0, len(wave))
	for _, p := range wave {
		if p.out != nil {
			outs = append(outs, p.out)
		}
	}
	return io.MultiWriter(outs...)
}
