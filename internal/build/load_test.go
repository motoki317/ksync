package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoader_RunsCommandWithRef(t *testing.T) {
	var calls []call
	exec := func(_ context.Context, dir string, env []string, argv []string, _, _ io.Writer) error {
		calls = append(calls, call{dir: dir, env: env, argv: argv})
		return nil
	}
	l := &Loader{Command: "k3d image import --cluster dev $KSYNC_IMAGE", Exec: exec}

	ref := "ghcr.io/team-a/api-b:ksync-012301230123"
	if err := l.Load(context.Background(), io.Discard, []string{ref}); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	c := calls[0]
	if c.dir != "" {
		t.Errorf("imageLoad must inherit ksync’s working directory, got %q", c.dir)
	}
	if want := []string{"sh", "-c", "k3d image import --cluster dev $KSYNC_IMAGE"}; !slices.Equal(c.argv, want) {
		t.Errorf("argv = %v, want %v", c.argv, want)
	}
	if want := "KSYNC_IMAGE=" + ref; !slices.Contains(c.env, want) {
		t.Errorf("env = %v, missing %q", c.env, want)
	}
}

func TestLoader_ExportsKubeContext(t *testing.T) {
	var calls []call
	exec := func(_ context.Context, dir string, env []string, argv []string, _, _ io.Writer) error {
		calls = append(calls, call{dir: dir, env: env, argv: argv})
		return nil
	}
	l := &Loader{Command: "true", KubeContext: "k3d-dev", Exec: exec}
	if err := l.Load(context.Background(), io.Discard, []string{"img:ksync-1"}); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := "KSYNC_CONTEXT=k3d-dev"; !slices.Contains(calls[0].env, want) {
		t.Errorf("env = %v, missing %q", calls[0].env, want)
	}
}

func TestLoader_BulkSetsImagesEnv(t *testing.T) {
	var calls []call
	exec := func(_ context.Context, dir string, env []string, argv []string, _, _ io.Writer) error {
		calls = append(calls, call{dir: dir, env: env, argv: argv})
		return nil
	}
	l := &Loader{Command: "k3d image import --cluster dev $KSYNC_IMAGES", Exec: exec}

	refs := []string{"a:ksync-000000000001", "b:ksync-000000000002", "c:ksync-000000000003"}
	if err := l.Load(context.Background(), io.Discard, refs); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1 (one bulk import)", len(calls))
	}
	if want := "KSYNC_IMAGES=" + strings.Join(refs, "\n"); !slices.Contains(calls[0].env, want) {
		t.Errorf("env = %v, missing %q", calls[0].env, want)
	}
	if want := "KSYNC_IMAGE=" + refs[0]; !slices.Contains(calls[0].env, want) {
		t.Errorf("env = %v, $KSYNC_IMAGE must hold the first ref %q", calls[0].env, want)
	}
}

func TestLoader_EmptyCommandIsNoOp(t *testing.T) {
	called := false
	exec := func(context.Context, string, []string, []string, io.Writer, io.Writer) error {
		called = true
		return nil
	}
	l := &Loader{Exec: exec}
	if err := l.Load(context.Background(), io.Discard, []string{"img:ksync-deadbeefdead"}); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if called {
		t.Error("empty command should not exec anything")
	}
}

func TestLoader_PropagatesError(t *testing.T) {
	wantErr := errors.New("import boom")
	exec := func(context.Context, string, []string, []string, io.Writer, io.Writer) error {
		return wantErr
	}
	l := &Loader{Command: "false", Exec: exec}
	err := l.Load(context.Background(), io.Discard, []string{"img:ksync-deadbeefdead"})
	if !errors.Is(err, wantErr) {
		t.Errorf("err = %v, want wrap of %v", err, wantErr)
	}
}

func TestLoader_SerializesConcurrentLoads(t *testing.T) {
	var inFlight, maxInFlight int32
	exec := func(context.Context, string, []string, []string, io.Writer, io.Writer) error {
		n := atomic.AddInt32(&inFlight, 1)
		for {
			m := atomic.LoadInt32(&maxInFlight)
			if n <= m || atomic.CompareAndSwapInt32(&maxInFlight, m, n) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond) // Give concurrent calls more time to overlap.
		atomic.AddInt32(&inFlight, -1)
		return nil
	}
	l := &Loader{Command: "k3d image import $KSYNC_IMAGES", Exec: exec}

	const n = 8
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ref := fmt.Sprintf("img-%d:ksync-%012d", i, i)
			if err := l.Load(context.Background(), io.Discard, []string{ref}); err != nil {
				t.Errorf("Load: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if maxInFlight != 1 {
		t.Errorf("max concurrent loads = %d, want 1 (loads must serialize)", maxInFlight)
	}
}

// Wait for the queue itself so all callers join the same wave before the leader exits.
func TestLoader_CoalescesQueuedLoads(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var waves [][]string
	exec := func(_ context.Context, _ string, env []string, _ []string, _, _ io.Writer) error {
		mu.Lock()
		first := len(waves) == 0
		waves = append(waves, imagesEnv(env))
		mu.Unlock()
		if first {
			close(started)
			<-release
		}
		return nil
	}
	l := &Loader{Command: "k3d image import $KSYNC_IMAGES", Exec: exec}

	var wg sync.WaitGroup
	load := func(ref string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := l.Load(context.Background(), io.Discard, []string{ref}); err != nil {
				t.Errorf("Load(%s): %v", ref, err)
			}
		}()
	}

	load("a:ksync-000000000001")
	<-started

	queued := []string{"b:ksync-000000000002", "c:ksync-000000000003", "d:ksync-000000000004"}
	for _, r := range queued {
		load(r)
	}
	for {
		l.mu.Lock()
		n := len(l.queue)
		l.mu.Unlock()
		if n == len(queued) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()

	if len(waves) != 2 {
		t.Fatalf("invocations = %d, want 2 (leader + one coalesced wave)", len(waves))
	}
	if want := []string{"a:ksync-000000000001"}; !slices.Equal(waves[0], want) {
		t.Errorf("first invocation refs = %v, want %v", waves[0], want)
	}
	got := slices.Clone(waves[1])
	slices.Sort(got)
	if !slices.Equal(got, queued) {
		t.Errorf("coalesced invocation refs = %v, want %v (all queued, one command)", got, queued)
	}
}

func imagesEnv(env []string) []string {
	const prefix = "KSYNC_IMAGES="
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, prefix); ok {
			return strings.Split(v, "\n")
		}
	}
	return nil
}
