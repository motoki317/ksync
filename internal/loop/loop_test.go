package loop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/render"
)

func TestPromptWakeupWithoutSchedulerWork(t *testing.T) {
	deadline := time.Unix(1, 0)
	for _, tc := range []struct {
		rule                          string
		prompting, abortPending, want bool
	}{
		{"a pending prompt needs a wakeup at the prompt deadline", false, false, true},
		{"a stale open prompt needs a wakeup at the prompt deadline even when no scheduler work is due", true, true, true},
		{"an unchanged open prompt needs no wakeup", true, false, false},
	} {
		got, ok := earliestDeadline(promptWakeup(deadline, tc.prompting, tc.abortPending))
		if ok != tc.want || (ok && !got.Equal(deadline)) {
			t.Errorf("%s: got %v, %v", tc.rule, got, ok)
		}
	}
}

func TestRun_SyncsAllAppsOnStartThenOnlyChangedOnes(t *testing.T) {
	tmp := t.TempDir()
	writeApp(t, tmp, "app1")
	writeApp(t, tmp, "app2")
	apps := []config.App{
		{Name: "app1", Path: filepath.Join(tmp, "app1")},
		{Name: "app2", Path: filepath.Join(tmp, "app2")},
	}
	rec := &recorder{calls: map[string]int{}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, apps, rec.sync, Options{Debounce: 30 * time.Millisecond})
	}()

	waitFor(t, func() bool { return rec.count("app1") == 1 && rec.count("app2") == 1 })

	writeFile(t, filepath.Join(tmp, "app1", "configmap.yaml"), configmapYAML("changed"))
	waitFor(t, func() bool { return rec.count("app1") == 2 })
	if got := rec.count("app2"); got != 1 {
		t.Errorf("app2 synced %d times, want 1 (it was not changed)", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestRun_ResyncTriggerReSyncsEveryApp(t *testing.T) {
	tmp := t.TempDir()
	writeApp(t, tmp, "app1")
	writeApp(t, tmp, "app2")
	apps := []config.App{
		{Name: "app1", Path: filepath.Join(tmp, "app1")},
		{Name: "app2", Path: filepath.Join(tmp, "app2")},
	}
	rec := &recorder{calls: map[string]int{}}
	resync := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, apps, rec.sync, Options{Debounce: 20 * time.Millisecond, Resync: resync})
	}()

	waitFor(t, func() bool { return rec.count("app1") == 1 && rec.count("app2") == 1 })

	resync <- struct{}{}
	waitFor(t, func() bool { return rec.count("app1") == 2 && rec.count("app2") == 2 })

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestRun_RetriesFailedSyncs(t *testing.T) {
	tmp := t.TempDir()
	writeApp(t, tmp, "app1")
	apps := []config.App{{Name: "app1", Path: filepath.Join(tmp, "app1")}}
	rec := &recorder{calls: map[string]int{}, failFirst: 1}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, apps, rec.sync, Options{RetryBase: 30 * time.Millisecond})
	}()

	waitFor(t, func() bool { return rec.count("app1") >= 2 })

	cancel()
	<-done
}

type logCapture struct {
	mu    sync.Mutex
	lines []string
}

func (c *logCapture) write(_, args string) {
	c.mu.Lock()
	c.lines = append(c.lines, args)
	c.mu.Unlock()
}

func (c *logCapture) has(sub string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.lines, func(l string) bool { return strings.Contains(l, sub) })
}

func TestRun_AnnouncesSyncRetryWithAttemptAndDelay(t *testing.T) {
	tmp := t.TempDir()
	writeApp(t, tmp, "shop")
	apps := []config.App{{Name: "shop", Path: filepath.Join(tmp, "shop")}}
	rec := &recorder{calls: map[string]int{}, failFirst: 2}
	cap := &logCapture{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, apps, rec.sync, Options{
			RetryBase: 30 * time.Millisecond,
			Log:       funcr.New(cap.write, funcr.Options{}),
		})
	}()

	waitFor(t, func() bool {
		return cap.has("shop: sync failed (attempt 1); retrying in 30ms: induced failure") &&
			cap.has("shop: sync failed (attempt 2); retrying in 60ms: induced failure")
	})
	waitFor(t, func() bool { return rec.count("shop") >= 3 })

	cancel()
	<-done
}

func TestRun_PassesRenderedObjectsToSync(t *testing.T) {
	tmp := t.TempDir()
	writeApp(t, tmp, "app1")
	apps := []config.App{{Name: "app1", Path: filepath.Join(tmp, "app1")}}
	var got []*unstructured.Unstructured
	var mu sync.Mutex
	syncFn := func(_ context.Context, _ string, objs []*unstructured.Unstructured) (SyncStats, error) {
		mu.Lock()
		defer mu.Unlock()
		got = objs
		return SyncStats{}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, apps, syncFn, Options{}) }()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 1 })
	mu.Lock()
	if got[0].GetKind() != "ConfigMap" || got[0].GetName() != "settings" {
		t.Errorf("synced object = %s/%s, want ConfigMap/settings", got[0].GetKind(), got[0].GetName())
	}
	mu.Unlock()
	cancel()
	<-done
}

func buildApp(t *testing.T, base string) config.App {
	t.Helper()
	writeFile(t, filepath.Join(base, "app1", "kustomization.yaml"), "resources:\n  - deployment.yaml\n")
	writeFile(t, filepath.Join(base, "app1", "deployment.yaml"), deploymentYAML)
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "Dockerfile"), "FROM scratch\n")
	writeFile(t, filepath.Join(src, "main.go"), "package main\n")
	return config.App{
		Name: "app1",
		Path: filepath.Join(base, "app1"),
		Build: []config.Build{{
			Image:      "api-b",
			Context:    src,
			Dockerfile: filepath.Join(src, "Dockerfile"),
		}},
	}
}

const deploymentYAML = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api-b
spec:
  selector:
    matchLabels: {app: api-b}
  template:
    metadata:
      labels: {app: api-b}
    spec:
      containers:
        - name: api
          image: api-b:main
`

type fakeBuilder struct {
	mu     sync.Mutex
	count  int
	calls  int
	maxLen int
	fail   int
	apps   []string
}

func (f *fakeBuilder) build(_ context.Context, app string, builds []config.Build) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.apps = append(f.apps, app)
	if len(builds) > f.maxLen {
		f.maxLen = len(builds)
	}
	refs := make([]string, len(builds))
	for i, b := range builds {
		f.count++
		if f.count <= f.fail {
			return nil, errors.New("induced build failure")
		}
		refs[i] = fmt.Sprintf("%s:ksync-%012d", b.Image, f.count)
	}
	return refs, nil
}

func (f *fakeBuilder) builds() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.count
}

func (f *fakeBuilder) widest() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxLen
}

func (f *fakeBuilder) batches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type objectSink struct {
	mu     sync.Mutex
	images []string
}

func (s *objectSink) sync(_ context.Context, _ string, objs []*unstructured.Unstructured) (SyncStats, error) {
	for _, obj := range objs {
		if obj.GetKind() != "Deployment" {
			continue
		}
		containers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
		img, _ := containers[0].(map[string]any)["image"].(string)
		s.mu.Lock()
		s.images = append(s.images, img)
		s.mu.Unlock()
	}
	return SyncStats{}, nil
}

func (s *objectSink) synced() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.images...)
}

func TestRun_BuildsOnStartupAndInjectsTheTag(t *testing.T) {
	tmp := t.TempDir()
	app := buildApp(t, tmp)
	builder := &fakeBuilder{}
	sink := &objectSink{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, Build: builder.build})
	}()

	waitFor(t, func() bool { return len(sink.synced()) == 1 })
	if got := sink.synced()[0]; got != "api-b:ksync-000000000001" {
		t.Errorf("synced image = %q, want the injected dev tag", got)
	}
	builder.mu.Lock()
	gotApp := builder.apps[0]
	builder.mu.Unlock()
	if gotApp != "app1" {
		t.Errorf("build func got app %q, want %q", gotApp, "app1")
	}

	writeFile(t, filepath.Join(tmp, "app1", "deployment.yaml"),
		strings.Replace(deploymentYAML, "name: api", "name: api-renamed", 1))
	waitFor(t, func() bool { return len(sink.synced()) == 2 })
	if got := builder.builds(); got != 1 {
		t.Errorf("builds = %d, want 1 (manifest edits must not rebuild)", got)
	}
	if got := sink.synced()[1]; got != "api-b:ksync-000000000001" {
		t.Errorf("synced image = %q, want the remembered dev tag", got)
	}

	writeFile(t, filepath.Join(tmp, "src", "main.go"), "package main // edited\n")
	waitFor(t, func() bool { return len(sink.synced()) == 3 })
	if got := builder.builds(); got != 2 {
		t.Errorf("builds = %d, want 2 (source edits rebuild)", got)
	}
	if got := sink.synced()[2]; got != "api-b:ksync-000000000002" {
		t.Errorf("synced image = %q, want the new dev tag", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestRun_ResyncRebuildsBuildApps(t *testing.T) {
	tmp := t.TempDir()
	app := buildApp(t, tmp)
	builder := &fakeBuilder{}
	sink := &objectSink{}
	resync := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, Build: builder.build, Resync: resync})
	}()

	waitFor(t, func() bool { return len(sink.synced()) == 1 })
	if got := builder.builds(); got != 1 {
		t.Fatalf("startup builds = %d, want 1", got)
	}

	resync <- struct{}{}
	waitFor(t, func() bool { return len(sink.synced()) == 2 })
	if got := builder.builds(); got != 2 {
		t.Errorf("builds after resync = %d, want 2 (a resync must rebuild, not redeploy the stale tag)", got)
	}
	if got := sink.synced()[1]; got != "api-b:ksync-000000000002" {
		t.Errorf("resync deployed %q, want the freshly rebuilt dev tag", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestRun_OverriddenImageTakesOverOnSourceChange(t *testing.T) {
	tmp := t.TempDir()
	app := buildApp(t, tmp)
	builder := &fakeBuilder{}
	sink := &objectSink{}
	overrides := map[string]render.Image{"api-b": {Name: "api-b", NewTag: "supplied-1"}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, Build: builder.build, Overrides: overrides})
	}()

	waitFor(t, func() bool { return len(sink.synced()) == 1 })
	if got := sink.synced()[0]; got != "api-b:supplied-1" {
		t.Errorf("startup synced image = %q, want the supplied override", got)
	}
	if got := builder.builds(); got != 0 {
		t.Errorf("startup builds = %d, want 0 (an overridden image is not built)", got)
	}

	writeFile(t, filepath.Join(tmp, "app1", "deployment.yaml"),
		strings.Replace(deploymentYAML, "name: api", "name: api-renamed", 1))
	waitFor(t, func() bool { return len(sink.synced()) == 2 })
	if got := sink.synced()[1]; got != "api-b:supplied-1" {
		t.Errorf("after manifest edit synced image = %q, want the override re-injected", got)
	}
	if got := builder.builds(); got != 0 {
		t.Errorf("after manifest edit builds = %d, want 0 (only a source change takes over)", got)
	}

	writeFile(t, filepath.Join(tmp, "src", "main.go"), "package main // edited\n")
	waitForRule(t, "a source edit to a fully overridden app must deploy the first built tag", func() bool { return builder.builds() == 1 && len(sink.synced()) == 3 })
	if got := sink.synced()[2]; got != "api-b:ksync-000000000001" {
		t.Errorf("after source edit synced image = %q, want the freshly built tag", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestRun_GateReleaseTakesOverOverride(t *testing.T) {
	tmp := t.TempDir()
	app := buildApp(t, tmp)
	app.Build[0].Name = "api-b"
	builder := &fakeBuilder{}
	sink := &objectSink{}
	overrides := map[string]render.Image{"api-b": {Name: "api-b", NewTag: "supplied-1"}}
	g := newFakeGate()
	defer g.close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, Build: builder.build, Overrides: overrides, Gate: g.gate()})
	}()

	waitFor(t, func() bool { return len(sink.synced()) == 1 })
	if got := sink.synced()[0]; got != "api-b:supplied-1" {
		t.Errorf("startup synced image = %q, want the supplied override", got)
	}

	writeFile(t, filepath.Join(tmp, "src", "main.go"), "package main // edited\n")
	waitFor(t, func() bool { return g.askCount() == 1 })
	items := g.lastAsk()
	if len(items) != 1 || items[0].App != "app1" || items[0].Build != 0 || items[0].Label != "api-b" {
		t.Fatalf("ask items = %+v, want one build item (app1, entry 0, api-b)", items)
	}
	if got := builder.builds(); got != 0 {
		t.Fatalf("build ran before confirmation: builds=%d, want 0 (held)", got)
	}

	g.decided <- Decision{Selected: items}
	waitFor(t, func() bool { return builder.builds() == 1 && len(sink.synced()) == 2 })
	if got := sink.synced()[1]; got != "api-b:ksync-000000000001" {
		t.Errorf("after takeover synced image = %q, want the freshly built tag", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestRun_OverriddenBuildRequiresBuilder(t *testing.T) {
	app := buildApp(t, t.TempDir())
	opts := Options{Overrides: map[string]render.Image{"api-b": {Name: "api-b", NewTag: "supplied-1"}}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := Run(ctx, []config.App{app}, (&objectSink{}).sync, opts)
	if err == nil || !strings.Contains(err.Error(), "no build function") {
		t.Fatalf("Run with an overridden build and no builder: got %v, want a missing build function error", err)
	}
}

// After a fully-overridden app takes over its entry, a full resync must rebuild
// that entry (a fresh tag, not the stale one) and must not deadlock.
func TestRun_ResyncAfterTakeoverRebuilds(t *testing.T) {
	tmp := t.TempDir()
	app := buildApp(t, tmp)
	builder := &fakeBuilder{}
	sink := &objectSink{}
	overrides := map[string]render.Image{"api-b": {Name: "api-b", NewTag: "supplied-1"}}
	resync := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, Build: builder.build, Overrides: overrides, Resync: resync})
	}()

	waitFor(t, func() bool { return len(sink.synced()) == 1 })
	if got := sink.synced()[0]; got != "api-b:supplied-1" {
		t.Fatalf("startup synced image = %q, want the supplied override", got)
	}

	resync <- struct{}{}
	waitForRule(t, "resync before takeover must redeploy the supplied ref without building", func() bool { return len(sink.synced()) == 2 })
	if got := sink.synced()[1]; got != "api-b:supplied-1" || builder.builds() != 0 {
		t.Fatalf("resync before takeover must redeploy the supplied ref without building: got %s, %d builds", got, builder.builds())
	}

	writeFile(t, filepath.Join(tmp, "src", "main.go"), "package main // edited\n")
	waitFor(t, func() bool { return builder.builds() == 1 && len(sink.synced()) == 3 })
	if got := sink.synced()[2]; got != "api-b:ksync-000000000001" {
		t.Fatalf("after takeover synced image = %q, want the first built tag", got)
	}

	resync <- struct{}{}
	waitForRule(t, "resync after takeover must deploy the second built tag", func() bool { return builder.builds() == 2 && len(sink.synced()) == 4 })
	if got := sink.synced()[3]; got != "api-b:ksync-000000000002" {
		t.Errorf("after resync synced image = %q, want the freshly rebuilt tag", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func groupApp(t *testing.T, base string) config.App {
	t.Helper()
	writeFile(t, filepath.Join(base, "app1", "kustomization.yaml"), "resources:\n  - deployment.yaml\n")
	writeFile(t, filepath.Join(base, "app1", "deployment.yaml"), twoImageDeploymentYAML)
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "main.go"), "package main\n")
	return config.App{
		Name: "app1",
		Path: filepath.Join(base, "app1"),
		Build: []config.Build{
			{Image: "api-b", Context: src, Group: "g"},
			{Image: "api-c", Context: src, Group: "g"},
		},
	}
}

const twoImageDeploymentYAML = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api-b
spec:
  selector:
    matchLabels: {app: api-b}
  template:
    metadata:
      labels: {app: api-b}
    spec:
      containers:
        - name: api
          image: api-b:main
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api-c
spec:
  selector:
    matchLabels: {app: api-c}
  template:
    metadata:
      labels: {app: api-c}
    spec:
      containers:
        - name: api
          image: api-c:main
`

func TestRun_PartiallyOverriddenStartup(t *testing.T) {
	app := groupApp(t, t.TempDir())
	builder := &fakeBuilder{}
	sink := &objectSink{}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err := Run(ctx, []config.App{app}, sink.sync, Options{
		Build: builder.build, Overrides: map[string]render.Image{"api-b": {Name: "api-b", NewTag: "supplied-1"}},
		Debounce: time.Millisecond, OnIdle: func(time.Duration) { cancel() },
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := builder.builds(); got != 1 {
		t.Errorf("startup built %d images, want only the non-overridden entry", got)
	}
	imgs := sink.synced()
	slices.Sort(imgs)
	if !slices.Equal(imgs, []string{"api-b:supplied-1", "api-c:ksync-000000000001"}) {
		t.Errorf("startup deployed %v, want the supplied first image and freshly built second image", imgs)
	}
}

func TestRun_BuildGroupBatchesDirtyMembers(t *testing.T) {
	tmp := t.TempDir()
	app := groupApp(t, tmp)
	builder := &fakeBuilder{}
	sink := &objectSink{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, Build: builder.build})
	}()

	waitFor(t, func() bool { return len(sink.synced()) == 2 })
	if got := builder.widest(); got != 2 {
		t.Errorf("widest batch = %d, want 2 (both group members built together)", got)
	}
	if imgs := sink.synced(); !slices.Contains(imgs, "api-b:ksync-000000000001") || !slices.Contains(imgs, "api-c:ksync-000000000002") {
		t.Errorf("synced images = %v, want both group tags injected", imgs)
	}

	calls := builder.batches()
	writeFile(t, filepath.Join(tmp, "src", "main.go"), "package main // edited\n")
	waitFor(t, func() bool { return len(sink.synced()) == 4 })
	if got := builder.batches() - calls; got != 1 {
		t.Errorf("batches for the shared edit = %d, want 1 (one bulk rebuild)", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// The barrier times out so a sequential build fails the peak check instead of hanging.
type concBuilder struct {
	want     int
	mu       sync.Mutex
	inFlight int
	peak     int
	n        int
	gate     chan struct{}
}

func newConcBuilder(want int) *concBuilder {
	return &concBuilder{want: want, gate: make(chan struct{})}
}

func (c *concBuilder) build(ctx context.Context, _ string, builds []config.Build) ([]string, error) {
	c.mu.Lock()
	c.inFlight++
	if c.inFlight > c.peak {
		c.peak = c.inFlight
	}
	if c.inFlight >= c.want {
		select {
		case <-c.gate:
		default:
			close(c.gate)
		}
	}
	c.mu.Unlock()

	select {
	case <-c.gate:
	case <-time.After(time.Second):
	case <-ctx.Done():
	}

	c.mu.Lock()
	c.inFlight--
	c.n++
	n := c.n
	c.mu.Unlock()
	refs := make([]string, len(builds))
	for i, b := range builds {
		refs[i] = fmt.Sprintf("%s:ksync-%012d", b.Image, n)
	}
	return refs, nil
}

func (c *concBuilder) peakConcurrency() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peak
}

func multiBuildApp(t *testing.T, base string, n int) config.App {
	t.Helper()
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "main.go"), "package main\n")
	names := []string{"api-b", "api-c", "api-d", "api-e", "api-f"}
	var resources []string
	var builds []config.Build
	for i := 0; i < n; i++ {
		img := names[i]
		writeFile(t, filepath.Join(base, "app1", img+".yaml"), oneDeploymentYAML(img))
		resources = append(resources, "  - "+img+".yaml")
		builds = append(builds, config.Build{Image: img, Context: src})
	}
	writeFile(t, filepath.Join(base, "app1", "kustomization.yaml"), "resources:\n"+strings.Join(resources, "\n")+"\n")
	return config.App{Name: "app1", Path: filepath.Join(base, "app1"), Build: builds}
}

func oneDeploymentYAML(img string) string {
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
spec:
  selector:
    matchLabels: {app: %[1]s}
  template:
    metadata:
      labels: {app: %[1]s}
    spec:
      containers:
        - name: api
          image: %[1]s:main
`, img)
}

func TestRun_BuildsIndependentBatchesConcurrently(t *testing.T) {
	tmp := t.TempDir()
	app := multiBuildApp(t, tmp, 3)
	builder := newConcBuilder(3)
	sink := &objectSink{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, MaxParallel: 4, Build: builder.build})
	}()

	waitFor(t, func() bool { return len(sink.synced()) == 3 })
	if got := builder.peakConcurrency(); got < 3 {
		t.Errorf("peak concurrent builds = %d, want 3 (independent batches must build in parallel)", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestRun_BuildConcurrencyRespectsMaxParallel(t *testing.T) {
	tmp := t.TempDir()
	app := multiBuildApp(t, tmp, 3)
	builder := newConcBuilder(2)
	sink := &objectSink{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, MaxParallel: 2, Build: builder.build})
	}()

	waitFor(t, func() bool { return len(sink.synced()) == 3 })
	if got := builder.peakConcurrency(); got > 2 {
		t.Errorf("peak concurrent builds = %d, want <= 2 (MaxParallel cap)", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestRun_DockerignoredChangeDoesNotRebuild(t *testing.T) {
	tmp := t.TempDir()
	app := buildApp(t, tmp)
	writeFile(t, filepath.Join(tmp, "src", ".dockerignore"), "*.md\n")
	builder := &fakeBuilder{}
	sink := &objectSink{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, Build: builder.build})
	}()
	waitFor(t, func() bool { return len(sink.synced()) == 1 })

	// Wait for a later manifest sync before checking that the ignored edit caused no build.
	writeFile(t, filepath.Join(tmp, "src", "NOTES.md"), "irrelevant\n")
	writeFile(t, filepath.Join(tmp, "app1", "deployment.yaml"),
		strings.Replace(deploymentYAML, "name: api", "name: api-renamed", 1))
	waitFor(t, func() bool { return len(sink.synced()) == 2 })
	if got := builder.builds(); got != 1 {
		t.Errorf("builds = %d, want 1 (dockerignored changes must not rebuild)", got)
	}

	cancel()
	<-done
}

func TestRun_FailedBuildRetriesAndBlocksSync(t *testing.T) {
	tmp := t.TempDir()
	app := buildApp(t, tmp)
	builder := &fakeBuilder{fail: 1}
	sink := &objectSink{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, RetryBase: 30 * time.Millisecond, Build: builder.build})
	}()

	waitFor(t, func() bool { return len(sink.synced()) == 1 })
	if got := builder.builds(); got != 2 {
		t.Errorf("builds = %d, want 2 (initial failure + retry)", got)
	}
	if got := sink.synced()[0]; got != "api-b:ksync-000000000002" {
		t.Errorf("synced image = %q, want the tag of the successful retry build", got)
	}

	cancel()
	<-done
}

func buildAppNamed(t *testing.T, base, name, img string) config.App {
	t.Helper()
	appDir := filepath.Join(base, name)
	writeFile(t, filepath.Join(appDir, "kustomization.yaml"), "resources:\n  - deployment.yaml\n")
	writeFile(t, filepath.Join(appDir, "deployment.yaml"), oneDeploymentYAML(img))
	src := filepath.Join(base, name+"-src")
	writeFile(t, filepath.Join(src, "Dockerfile"), "FROM scratch\n")
	writeFile(t, filepath.Join(src, "main.go"), "package main\n")
	return config.App{
		Name:  name,
		Path:  appDir,
		Build: []config.Build{{Image: img, Context: src, Dockerfile: filepath.Join(src, "Dockerfile")}},
	}
}

func consumerApp(t *testing.T, base, name string, needs ...string) config.App {
	t.Helper()
	appDir := filepath.Join(base, name)
	writeFile(t, filepath.Join(appDir, "kustomization.yaml"), "resources: [deployment.yaml]\n")
	writeFile(t, filepath.Join(appDir, "deployment.yaml"), consumerDeploymentYAML)
	return config.App{Name: name, Path: appDir, Needs: needs}
}

var consumerDeploymentYAML = strings.Replace(deploymentYAML, "image: api-b:main", "image: seed:manifest\n          imagePullPolicy: Always", 1)

func neededBuildsForApps(apps []config.App) map[string][]config.BuildRef {
	cfg := &config.Config{Apps: apps}
	refs := make(map[string][]config.BuildRef)
	for _, app := range apps {
		refs[app.Name] = cfg.NeededBuilds(app)
	}
	return refs
}

type appObjectSinks map[string]*objectSink

func (s appObjectSinks) sync(ctx context.Context, app string, objs []*unstructured.Unstructured) (SyncStats, error) {
	return s[app].sync(ctx, app, objs)
}

func startTestLoop(t *testing.T, apps []config.App, syncFn SyncFunc, opts Options) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, apps, syncFn, opts) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Run did not stop after cancellation")
		}
	})
}

func TestRun_ConsumerDeploysNeededTag(t *testing.T) {
	tmp := t.TempDir()
	owner := buildAppNamed(t, tmp, "team-a", "seed")
	consumer := consumerApp(t, tmp, "api-b", "team-a")
	apps := []config.App{consumer, owner}
	builder := &fakeBuilder{}
	sinks := appObjectSinks{"team-a": {}, "api-b": {}}
	idle := &idleRecorder{}
	syncFn := func(ctx context.Context, app string, objs []*unstructured.Unstructured) (SyncStats, error) {
		if app == "api-b" {
			containers, _, _ := unstructured.NestedSlice(objs[0].Object, "spec", "template", "spec", "containers")
			if got := containers[0].(map[string]any)["imagePullPolicy"]; got != "IfNotPresent" {
				t.Errorf("consumer imagePullPolicy = %v, want IfNotPresent", got)
			}
		}
		return sinks.sync(ctx, app, objs)
	}
	startTestLoop(t, apps, syncFn, Options{
		Debounce: 10 * time.Millisecond, Build: builder.build,
		NeededBuilds: neededBuildsForApps(apps), OnIdle: idle.onIdle,
	})
	waitFor(t, func() bool { return idle.count() == 1 })
	for _, name := range []string{"team-a", "api-b"} {
		if got := sinks[name].synced(); !slices.Equal(got, []string{"seed:ksync-000000000001"}) {
			t.Errorf("%s images = %v, want owner's dev tag", name, got)
		}
	}
}

func TestRun_ConsumerRebuildWaitsForOwner(t *testing.T) {
	tmp := t.TempDir()
	owner := buildAppNamed(t, tmp, "team-a", "seed")
	consumer := consumerApp(t, tmp, "api-b", "team-a")
	apps := []config.App{consumer, owner}
	builder := &fakeBuilder{}
	sinks := appObjectSinks{"team-a": {}, "api-b": {}}
	idle := &idleRecorder{}
	releaseOwner := make(chan struct{})
	syncFn := func(ctx context.Context, app string, objs []*unstructured.Unstructured) (SyncStats, error) {
		stats, err := sinks.sync(ctx, app, objs)
		if app == "team-a" && len(sinks[app].synced()) == 2 {
			select {
			case <-releaseOwner:
			case <-ctx.Done():
			}
		}
		return stats, err
	}
	startTestLoop(t, apps, syncFn, Options{
		Debounce: 10 * time.Millisecond, Build: builder.build,
		NeededBuilds: neededBuildsForApps(apps), OnIdle: idle.onIdle,
	})
	waitFor(t, func() bool { return idle.count() == 1 })
	writeFile(t, filepath.Join(owner.Build[0].Context, "main.go"), "package main // changed\n")
	waitFor(t, func() bool { return len(sinks["team-a"].synced()) == 2 })
	if got := sinks["api-b"].synced(); len(got) != 1 {
		t.Fatalf("consumer deployed before owner finished: %v", got)
	}
	close(releaseOwner)
	waitFor(t, func() bool { return idle.count() == 2 })
	if got := sinks["api-b"].synced(); !slices.Equal(got, []string{"seed:ksync-000000000001", "seed:ksync-000000000002"}) {
		t.Errorf("consumer images = %v, want rebuilt tag after owner", got)
	}
}

func TestRun_ConsumerSkipsUnchangedOrUnusedNeededImage(t *testing.T) {
	for _, scenario := range []string{"same tag", "unreferenced image", "another entry", "patched image", "no images"} {
		t.Run(scenario, func(t *testing.T) {
			tmp := t.TempDir()
			owner := buildAppNamed(t, tmp, "team-a", "seed")
			consumer := consumerApp(t, tmp, "api-b", "team-a")
			changedSource := owner.Build[0].Context
			switch scenario {
			case "unreferenced image":
				writeFile(t, filepath.Join(consumer.Path, "deployment.yaml"), strings.ReplaceAll(consumerDeploymentYAML, "seed:manifest", "proxy:manifest"))
			case "another entry":
				other := buildAppNamed(t, tmp, "shop", "worker")
				owner.Build = append(owner.Build, other.Build[0])
				changedSource = other.Build[0].Context
			case "patched image":
				consumer.Patches = []config.Patch{{
					Target: config.PatchTarget{Kind: "Deployment", Name: "api-b"},
					Patch:  `[{"op":"replace","path":"/spec/template/spec/containers/0/image","value":"proxy:manifest"}]`,
				}}
			case "no images":
				writeFile(t, filepath.Join(consumer.Path, "deployment.yaml"), configmapYAML("hello"))
			}
			apps := []config.App{owner, consumer}
			builder := &fakeBuilder{}
			buildFn := func(ctx context.Context, app string, entries []config.Build) ([]string, error) {
				refs, err := builder.build(ctx, app, entries)
				if scenario == "same tag" {
					for i, entry := range entries {
						refs[i] = entry.Image + ":ksync-000000000001"
					}
				}
				return refs, err
			}
			rec := &recorder{calls: map[string]int{}}
			idle := &idleRecorder{}
			startTestLoop(t, apps, rec.sync, Options{
				Debounce: 10 * time.Millisecond, Build: buildFn,
				NeededBuilds: neededBuildsForApps(apps), OnIdle: idle.onIdle,
			})
			waitFor(t, func() bool { return idle.count() == 1 })
			writeFile(t, filepath.Join(changedSource, "main.go"), "package main // changed\n")
			waitFor(t, func() bool { return idle.count() == 2 })
			if got := rec.count("api-b"); got != 1 {
				t.Errorf("consumer deploys = %d, want 1", got)
			}
			if got := rec.count("team-a"); got != 2 {
				t.Errorf("owner deploys = %d, want 2", got)
			}
		})
	}
}

func TestRun_ConsumerInFlightReceivesNewNeededTag(t *testing.T) {
	tmp := t.TempDir()
	owner := buildAppNamed(t, tmp, "team-a", "seed")
	consumer := consumerApp(t, tmp, "api-b", "team-a")
	writeFile(t, filepath.Join(consumer.Path, "deployment.yaml"), strings.ReplaceAll(consumerDeploymentYAML, "seed:manifest", "proxy:manifest"))
	apps := []config.App{owner, consumer}
	builder := &fakeBuilder{}
	sinks := appObjectSinks{"team-a": {}, "api-b": {}}
	idle := &idleRecorder{}
	releaseConsumer := make(chan struct{})
	syncFn := func(ctx context.Context, app string, objs []*unstructured.Unstructured) (SyncStats, error) {
		stats, err := sinks.sync(ctx, app, objs)
		if app == "api-b" && len(sinks[app].synced()) == 2 {
			select {
			case <-releaseConsumer:
			case <-ctx.Done():
			}
		}
		return stats, err
	}
	startTestLoop(t, apps, syncFn, Options{
		Debounce: 10 * time.Millisecond, Build: builder.build,
		NeededBuilds: neededBuildsForApps(apps), OnIdle: idle.onIdle,
	})
	waitFor(t, func() bool { return idle.count() == 1 })
	writeFile(t, filepath.Join(consumer.Path, "deployment.yaml"), consumerDeploymentYAML)
	waitFor(t, func() bool { return len(sinks["api-b"].synced()) == 2 })
	writeFile(t, filepath.Join(owner.Build[0].Context, "main.go"), "package main // changed\n")
	waitFor(t, func() bool { return len(sinks["team-a"].synced()) == 2 })
	close(releaseConsumer)
	waitFor(t, func() bool { return idle.count() == 2 })
	want := []string{"proxy:manifest", "seed:ksync-000000000001", "seed:ksync-000000000002"}
	if got := sinks["api-b"].synced(); !slices.Equal(got, want) {
		t.Errorf("consumer images = %v, want %v", got, want)
	}
}

func TestRun_ConsumerOverrideTakeover(t *testing.T) {
	for _, override := range []render.Image{
		{Name: "seed", NewName: "ghcr.io/app/seed", NewTag: "supplied"},
		{Name: "seed", NewTag: "ksync-000000000001"},
	} {
		t.Run(override.NewTag, func(t *testing.T) {
			tmp := t.TempDir()
			owner := buildAppNamed(t, tmp, "team-a", "seed")
			consumer := consumerApp(t, tmp, "api-b", "team-a")
			apps := []config.App{owner, consumer}
			builder := &fakeBuilder{}
			sinks := appObjectSinks{"team-a": {}, "api-b": {}}
			idle := &idleRecorder{}
			startTestLoop(t, apps, sinks.sync, Options{
				Debounce: 10 * time.Millisecond, Build: builder.build,
				NeededBuilds: neededBuildsForApps(apps), OnIdle: idle.onIdle,
				Overrides: map[string]render.Image{"seed": override},
			})
			waitFor(t, func() bool { return idle.count() == 1 })
			name := "seed"
			if override.NewName != "" {
				name = override.NewName
			}
			want := []string{name + ":" + override.NewTag}
			if got := sinks["api-b"].synced(); !slices.Equal(got, want) {
				t.Fatalf("consumer images = %v, want override %v", got, want)
			}
			if got := builder.builds(); got != 0 {
				t.Fatalf("startup builds = %d, want 0", got)
			}
			writeFile(t, filepath.Join(owner.Build[0].Context, "main.go"), "package main // changed\n")
			waitFor(t, func() bool { return idle.count() == 2 })
			want = append(want, "seed:ksync-000000000001")
			if got := sinks["api-b"].synced(); !slices.Equal(got, want) {
				t.Errorf("consumer images after takeover = %v, want %v", got, want)
			}
		})
	}
}

func TestRun_NeedOutsideLoopUsesOnlyOverrides(t *testing.T) {
	for _, supplied := range []bool{false, true} {
		t.Run(fmt.Sprint(supplied), func(t *testing.T) {
			tmp := t.TempDir()
			owner := buildAppNamed(t, tmp, "team-a", "seed")
			consumer := consumerApp(t, tmp, "api-b", "team-a")
			allApps := []config.App{owner, consumer}
			var overrides map[string]render.Image
			want := "seed:manifest"
			if supplied {
				overrides = map[string]render.Image{"seed": {Name: "seed", NewTag: "supplied"}}
				want = "seed:supplied"
			}
			sink := &objectSink{}
			idle := &idleRecorder{}
			startTestLoop(t, []config.App{consumer}, sink.sync, Options{
				Debounce: 10 * time.Millisecond, Overrides: overrides,
				NeededBuilds: neededBuildsForApps(allApps), OnIdle: idle.onIdle,
			})
			waitFor(t, func() bool { return idle.count() == 1 })
			if got := sink.synced(); !slices.Equal(got, []string{want}) {
				t.Errorf("consumer images = %v, want %s", got, want)
			}
		})
	}
}

func TestRun_NeedNotesSeePatchedRepos(t *testing.T) {
	consumer := consumerApp(t, t.TempDir(), "api-b", "team-a")
	consumer.Patches = []config.Patch{{
		Target: config.PatchTarget{Kind: "Deployment", Name: "api-b"},
		Patch:  `[{"op":"replace","path":"/spec/template/spec/containers/0/image","value":"worker:manifest"}]`,
	}}
	refs := make(chan map[string]bool, 1)
	sink := &objectSink{}
	startTestLoop(t, []config.App{consumer}, sink.sync, Options{
		NeededBuilds: map[string][]config.BuildRef{"api-b": {{App: "team-a", Image: "worker"}}},
		Overrides:    map[string]render.Image{"worker": {Name: "worker", NewName: "ghcr.io/app/worker", NewTag: "supplied"}},
		OnRender: func(app string, repos map[string]bool) {
			if app != "api-b" {
				t.Errorf("rendered app = %s, want api-b", app)
			}
			refs <- repos
		},
	})
	waitFor(t, func() bool { return len(sink.synced()) == 1 })
	select {
	case got := <-refs:
		if len(got) != 1 || !got["worker"] {
			t.Errorf("referenced repos = %v, want patched worker before override", got)
		}
	default:
		t.Error("OnRender did not run before sync")
	}
	if got := sink.synced(); !slices.Equal(got, []string{"ghcr.io/app/worker:supplied"}) {
		t.Errorf("image injection must win over the patch: got %v", got)
	}
}

func TestRun_NeedNotesSkipAppWithoutNeededBuilds(t *testing.T) {
	app := consumerApp(t, t.TempDir(), "plain")
	rec := &recorder{calls: map[string]int{}}
	startTestLoop(t, []config.App{app}, rec.sync, Options{
		Debounce: 10 * time.Millisecond,
		OnRender: func(app string, _ map[string]bool) {
			t.Errorf("OnRender called for %s without needed builds", app)
		},
	})
	waitFor(t, func() bool { return rec.count("plain") == 1 })
}

func TestRun_ConsumerDirectOnlyNeeds(t *testing.T) {
	tmp := t.TempDir()
	owner := buildAppNamed(t, tmp, "team-a", "seed")
	consumer := consumerApp(t, tmp, "api-b", "team-a")
	transitive := consumerApp(t, tmp, "shop", "api-b")
	unrelated := consumerApp(t, tmp, "plain")
	apps := []config.App{owner, consumer, transitive, unrelated}
	builder := &fakeBuilder{}
	sinks := appObjectSinks{"team-a": {}, "api-b": {}, "shop": {}, "plain": {}}
	idle := &idleRecorder{}
	startTestLoop(t, apps, sinks.sync, Options{
		Debounce: 10 * time.Millisecond, Build: builder.build,
		NeededBuilds: neededBuildsForApps(apps), OnIdle: idle.onIdle,
	})
	waitFor(t, func() bool { return idle.count() == 1 })
	writeFile(t, filepath.Join(owner.Build[0].Context, "main.go"), "package main // changed\n")
	waitFor(t, func() bool { return idle.count() == 2 })
	for _, name := range []string{"shop", "plain"} {
		if got := sinks[name].synced(); !slices.Equal(got, []string{"seed:manifest"}) {
			t.Errorf("%s images = %v, want only its initial manifest ref", name, got)
		}
	}
	if got := sinks["api-b"].synced(); len(got) != 2 {
		t.Errorf("direct consumer images = %v, want two deploys", got)
	}
}

func TestRun_ConsumerGateReleaseReSyncs(t *testing.T) {
	tmp := t.TempDir()
	owner := buildAppNamed(t, tmp, "team-a", "seed")
	owner.Build[0].Name = "seed"
	consumer := consumerApp(t, tmp, "api-b", "team-a")
	apps := []config.App{owner, consumer}
	builder := &fakeBuilder{}
	sinks := appObjectSinks{"team-a": {}, "api-b": {}}
	idle := &idleRecorder{}
	g := newFakeGate()
	t.Cleanup(g.close)
	startTestLoop(t, apps, sinks.sync, Options{
		Debounce: 10 * time.Millisecond, Build: builder.build, Gate: g.gate(),
		NeededBuilds: neededBuildsForApps(apps), OnIdle: idle.onIdle,
	})
	waitFor(t, func() bool { return idle.count() == 1 })
	writeFile(t, filepath.Join(owner.Build[0].Context, "main.go"), "package main // changed\n")
	waitFor(t, func() bool { return g.askCount() == 1 })
	items := g.lastAsk()
	wantItems := []PendingItem{{App: "team-a", Build: 0, Label: "seed"}}
	if !slices.Equal(items, wantItems) {
		t.Fatalf("prompt items = %+v, want %+v", items, wantItems)
	}
	if builder.builds() != 1 || len(sinks["api-b"].synced()) != 1 {
		t.Fatal("consumer rebuilt or redeployed before confirmation")
	}
	g.decided <- Decision{Selected: items}
	waitFor(t, func() bool { return idle.count() == 2 })
	if got := sinks["api-b"].synced(); !slices.Equal(got, []string{"seed:ksync-000000000001", "seed:ksync-000000000002"}) {
		t.Errorf("consumer images = %v, want new tag after confirmation", got)
	}
}

func TestRun_ConsumerGateClearsHeldManifestChange(t *testing.T) {
	tmp := t.TempDir()
	owner := buildAppNamed(t, tmp, "team-a", "seed")
	owner.Build[0].Name = "seed"
	consumer := consumerApp(t, tmp, "api-b", "team-a")
	plain := consumerApp(t, tmp, "plain")
	apps := []config.App{owner, consumer, plain}
	builder := &fakeBuilder{}
	sinks := appObjectSinks{"team-a": {}, "api-b": {}, "plain": {}}
	idle := &idleRecorder{}
	g := newFakeGate()
	t.Cleanup(g.close)
	startTestLoop(t, apps, sinks.sync, Options{
		Debounce: 10 * time.Millisecond, Build: builder.build, Gate: g.gate(),
		NeededBuilds: neededBuildsForApps(apps), OnIdle: idle.onIdle,
	})
	waitFor(t, func() bool { return idle.count() == 1 })
	writeFile(t, filepath.Join(consumer.Path, "deployment.yaml"), strings.Replace(consumerDeploymentYAML, "seed:manifest", "seed:held", 1))
	waitFor(t, func() bool { return g.askCount() == 1 })
	writeFile(t, filepath.Join(owner.Build[0].Context, "main.go"), "package main // changed\n")
	build := PendingItem{App: "team-a", Build: 0, Label: "seed"}
	waitFor(t, func() bool { return slices.Contains(g.lastAsk(), build) })
	if got := g.lastAsk(); !slices.Equal(got, []PendingItem{build, {App: "api-b", Build: DeployOnly, Label: "api-b"}}) {
		t.Fatalf("prompt = %+v, want owner build and held consumer deploy", got)
	}
	g.decided <- Decision{Selected: []PendingItem{build}}
	waitFor(t, func() bool { return idle.count() == 2 })
	if got := sinks["api-b"].synced(); !slices.Equal(got, []string{"seed:ksync-000000000001", "seed:ksync-000000000002"}) {
		t.Fatalf("consumer images = %v, want new tag", got)
	}
	writeFile(t, filepath.Join(plain.Path, "deployment.yaml"), strings.Replace(consumerDeploymentYAML, "seed:manifest", "seed:next", 1))
	deploy := PendingItem{App: "plain", Build: DeployOnly, Label: "plain"}
	waitFor(t, func() bool { return slices.Contains(g.lastAsk(), deploy) })
	if got := g.lastAsk(); !slices.Equal(got, []PendingItem{deploy}) {
		t.Errorf("prompt after consumer re-sync = %+v, want only %+v", got, deploy)
	}
}

func TestRun_DependentBuildsWhileDependencyDeploys(t *testing.T) {
	tmp := t.TempDir()
	a := buildAppNamed(t, tmp, "a", "img-a")
	b := buildAppNamed(t, tmp, "b", "img-b")
	b.Needs = []string{"a"}

	var once sync.Once
	bBuildStarted := make(chan struct{})
	releaseADeploy := make(chan struct{})
	builder := func(_ context.Context, app string, builds []config.Build) ([]string, error) {
		if app == "b" {
			once.Do(func() { close(bBuildStarted) })
		}
		refs := make([]string, len(builds))
		for i, bld := range builds {
			refs[i] = bld.Image + ":ksync-000000000001"
		}
		return refs, nil
	}

	var mu sync.Mutex
	deployed := map[string]int{}
	syncFn := func(_ context.Context, app string, _ []*unstructured.Unstructured) (SyncStats, error) {
		if app == "a" {
			<-releaseADeploy
		}
		mu.Lock()
		deployed[app]++
		mu.Unlock()
		return SyncStats{}, nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{a, b}, syncFn, Options{Debounce: 10 * time.Millisecond, Build: builder})
	}()

	select {
	case <-bBuildStarted:
	case <-time.After(3 * time.Second):
		close(releaseADeploy) // let Run exit on test failure
		cancel()
		<-done
		t.Fatal("b's build did not start while a's deploy was in flight — builds are still gated by needs")
	}
	close(releaseADeploy)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return deployed["a"] == 1 && deployed["b"] == 1 })

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

type fakeGate struct {
	mu      sync.Mutex
	asks    [][]PendingItem
	aborts  int
	decided chan Decision
	done    chan struct{} // cleanup must unblock a pending abort send
}

func newFakeGate() *fakeGate {
	return &fakeGate{decided: make(chan Decision), done: make(chan struct{})}
}

func (g *fakeGate) gate() *Gate { return &Gate{Ask: g.ask, Abort: g.abort, Decisions: g.decided} }

func (g *fakeGate) ask(items []PendingItem) {
	g.mu.Lock()
	g.asks = append(g.asks, items)
	g.mu.Unlock()
}

// Send Reask asynchronously: the loop calls Abort and cannot receive until it returns.
func (g *fakeGate) abort() {
	g.mu.Lock()
	g.aborts++
	g.mu.Unlock()
	go func() {
		select {
		case g.decided <- Decision{Reask: true}:
		case <-g.done:
		}
	}()
}

func (g *fakeGate) abortCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.aborts
}

func (g *fakeGate) close() { close(g.done) }

func (g *fakeGate) askCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.asks)
}

func (g *fakeGate) lastAsk() []PendingItem {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.asks) == 0 {
		return nil
	}
	return append([]PendingItem(nil), g.asks[len(g.asks)-1]...)
}

func TestRun_GateHoldsBuildUntilDecision(t *testing.T) {
	tmp := t.TempDir()
	app := buildApp(t, tmp)
	app.Build[0].Name = "api-b"
	builder := &fakeBuilder{}
	sink := &objectSink{}
	g := newFakeGate()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, Build: builder.build, Gate: g.gate()})
	}()

	waitFor(t, func() bool { return len(sink.synced()) == 1 && builder.builds() == 1 })

	writeFile(t, filepath.Join(tmp, "src", "main.go"), "package main // edited\n")
	waitFor(t, func() bool { return g.askCount() == 1 })
	items := g.lastAsk()
	if len(items) != 1 || items[0].App != "app1" || items[0].Build != 0 || items[0].Label != "api-b" {
		t.Fatalf("ask items = %+v, want one build item (app1, entry 0, api-b)", items)
	}
	if got := builder.builds(); got != 1 {
		t.Fatalf("build ran before the decision: builds=%d, want 1 (held)", got)
	}

	g.decided <- Decision{Selected: items}
	waitFor(t, func() bool { return builder.builds() == 2 && len(sink.synced()) == 2 })

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestRun_GateSkipBuildsNothing(t *testing.T) {
	tmp := t.TempDir()
	app := buildApp(t, tmp)
	builder := &fakeBuilder{}
	sink := &objectSink{}
	g := newFakeGate()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, Build: builder.build, Gate: g.gate()})
	}()
	waitFor(t, func() bool { return builder.builds() == 1 })

	writeFile(t, filepath.Join(tmp, "src", "main.go"), "package main // edit 1\n")
	waitFor(t, func() bool { return g.askCount() == 1 })
	g.decided <- Decision{}

	time.Sleep(100 * time.Millisecond)
	if got := builder.builds(); got != 1 {
		t.Fatalf("skip built anyway: builds=%d, want 1", got)
	}

	writeFile(t, filepath.Join(tmp, "src", "main.go"), "package main // edit 2\n")
	waitFor(t, func() bool { return g.askCount() == 2 })

	cancel()
	<-done
}

func TestRun_GateManifestChangeIsDeployOnly(t *testing.T) {
	tmp := t.TempDir()
	app := buildApp(t, tmp)
	builder := &fakeBuilder{}
	sink := &objectSink{}
	g := newFakeGate()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, Build: builder.build, Gate: g.gate()})
	}()
	waitFor(t, func() bool { return len(sink.synced()) == 1 && builder.builds() == 1 })

	writeFile(t, filepath.Join(tmp, "app1", "deployment.yaml"),
		strings.Replace(deploymentYAML, "name: api", "name: api-renamed", 1))
	waitFor(t, func() bool { return g.askCount() == 1 })
	items := g.lastAsk()
	if len(items) != 1 || items[0].Build != DeployOnly || items[0].App != "app1" {
		t.Fatalf("ask items = %+v, want one deploy-only item for app1", items)
	}

	g.decided <- Decision{Selected: items}
	waitFor(t, func() bool { return len(sink.synced()) == 2 })
	if got := builder.builds(); got != 1 {
		t.Errorf("manifest-only change rebuilt: builds=%d, want 1", got)
	}

	cancel()
	<-done
}

func TestRun_GateSubsetLeavesRemainderPending(t *testing.T) {
	tmp := t.TempDir()
	app := multiBuildApp(t, tmp, 2)
	builder := &fakeBuilder{}
	sink := &objectSink{}
	g := newFakeGate()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, MaxParallel: 4, Build: builder.build, Gate: g.gate()})
	}()
	waitFor(t, func() bool { return builder.builds() == 2 })

	writeFile(t, filepath.Join(tmp, "src", "main.go"), "package main // edited\n")
	waitFor(t, func() bool { return g.askCount() == 1 })
	items := g.lastAsk()
	if len(items) != 2 {
		t.Fatalf("ask items = %+v, want both dirty images", items)
	}

	g.decided <- Decision{Selected: items[:1]}
	waitFor(t, func() bool { return builder.builds() == 3 })
	waitFor(t, func() bool { return g.askCount() == 2 })
	remainder := g.lastAsk()
	if len(remainder) != 1 || remainder[0].App != items[1].App || remainder[0].Build != items[1].Build {
		t.Fatalf("re-offer = %+v, want only the unselected image %+v", remainder, items[1])
	}
	if got := builder.builds(); got != 3 {
		t.Errorf("the unselected image built without being chosen: builds=%d, want 3", got)
	}

	cancel()
	<-done
}

func TestRun_GateFoldsNewChangeIntoOpenPrompt(t *testing.T) {
	tmp := t.TempDir()
	appA := buildApp(t, tmp)
	appA.Build[0].Name = "api-b"
	srcB := filepath.Join(tmp, "srcB")
	writeFile(t, filepath.Join(srcB, "Dockerfile"), "FROM scratch\n")
	writeFile(t, filepath.Join(srcB, "main.go"), "package main\n")
	writeFile(t, filepath.Join(tmp, "app2", "kustomization.yaml"), "resources:\n  - api-c.yaml\n")
	writeFile(t, filepath.Join(tmp, "app2", "api-c.yaml"), oneDeploymentYAML("api-c"))
	appB := config.App{
		Name: "app2",
		Path: filepath.Join(tmp, "app2"),
		Build: []config.Build{{
			Image: "api-c", Name: "api-c", Context: srcB, Dockerfile: filepath.Join(srcB, "Dockerfile"),
		}},
	}

	builder := &fakeBuilder{}
	sink := &objectSink{}
	g := newFakeGate()
	defer g.close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{appA, appB}, sink.sync, Options{Debounce: 20 * time.Millisecond, MaxParallel: 4, Build: builder.build, Gate: g.gate()})
	}()
	waitFor(t, func() bool { return builder.builds() == 2 && len(sink.synced()) == 2 })

	writeFile(t, filepath.Join(tmp, "src", "main.go"), "package main // A\n")
	waitFor(t, func() bool { return g.askCount() == 1 })
	if items := g.lastAsk(); len(items) != 1 || items[0].App != "app1" {
		t.Fatalf("first ask = %+v, want one item for app1", items)
	}

	writeFile(t, filepath.Join(srcB, "main.go"), "package main // B\n")
	waitFor(t, func() bool { return len(g.lastAsk()) == 2 })
	if g.abortCount() == 0 {
		t.Errorf("the open prompt should have been aborted to refresh it")
	}
	apps := map[string]bool{}
	for _, it := range g.lastAsk() {
		apps[it.App] = true
	}
	if !apps["app1"] || !apps["app2"] {
		t.Fatalf("re-ask = %+v, want both app1 and app2", g.lastAsk())
	}
	if got := builder.builds(); got != 2 {
		t.Fatalf("a held change built before any decision: builds=%d, want 2", got)
	}

	g.decided <- Decision{Selected: g.lastAsk()}
	waitFor(t, func() bool { return builder.builds() == 4 })

	cancel()
	<-done
}

type idleRecorder struct {
	mu    sync.Mutex
	calls int
	last  time.Duration
}

func (r *idleRecorder) onIdle(took time.Duration) {
	r.mu.Lock()
	r.calls++
	r.last = took
	r.mu.Unlock()
}

func (r *idleRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *idleRecorder) lastTook() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

func TestRun_OnIdleFiresOncePerBatch(t *testing.T) {
	tmp := t.TempDir()
	writeApp(t, tmp, "app1")
	writeApp(t, tmp, "app2")
	apps := []config.App{
		{Name: "app1", Path: filepath.Join(tmp, "app1")},
		{Name: "app2", Path: filepath.Join(tmp, "app2")},
	}
	rec := &recorder{calls: map[string]int{}}
	idle := &idleRecorder{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, apps, rec.sync, Options{Debounce: 20 * time.Millisecond, OnIdle: idle.onIdle})
	}()

	waitFor(t, func() bool { return rec.count("app1") == 1 && rec.count("app2") == 1 })
	waitFor(t, func() bool { return idle.count() == 1 })
	if idle.lastTook() <= 0 {
		t.Errorf("OnIdle took = %v, want a positive batch duration", idle.lastTook())
	}

	writeFile(t, filepath.Join(tmp, "app1", "configmap.yaml"), configmapYAML("changed"))
	waitFor(t, func() bool { return idle.count() == 2 })

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestRun_OnIdleNotFiredByHeldGateChange(t *testing.T) {
	tmp := t.TempDir()
	app := buildApp(t, tmp)
	builder := &fakeBuilder{}
	sink := &objectSink{}
	g := newFakeGate()
	idle := &idleRecorder{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []config.App{app}, sink.sync, Options{Debounce: 20 * time.Millisecond, Build: builder.build, Gate: g.gate(), OnIdle: idle.onIdle})
	}()
	waitFor(t, func() bool { return len(sink.synced()) == 1 })
	waitFor(t, func() bool { return idle.count() == 1 })

	writeFile(t, filepath.Join(tmp, "src", "main.go"), "package main // edited\n")
	waitFor(t, func() bool { return g.askCount() == 1 })
	g.decided <- Decision{}

	time.Sleep(100 * time.Millisecond)
	if got := idle.count(); got != 1 {
		t.Errorf("a held/skipped change must not fire OnIdle: count=%d, want 1", got)
	}

	cancel()
	<-done
}

type recorder struct {
	mu        sync.Mutex
	calls     map[string]int
	failFirst int
}

func (r *recorder) sync(_ context.Context, app string, _ []*unstructured.Unstructured) (SyncStats, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[app]++
	if r.calls[app] <= r.failFirst {
		return SyncStats{}, errors.New("induced failure")
	}
	return SyncStats{}, nil
}

func (r *recorder) count(app string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[app]
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	waitForRule(t, "condition not reached within deadline", cond)
}

func waitForRule(t *testing.T, rule string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(rule)
}

func writeApp(t *testing.T, base, name string) {
	t.Helper()
	writeFile(t, filepath.Join(base, name, "kustomization.yaml"), "resources:\n  - configmap.yaml\n")
	writeFile(t, filepath.Join(base, name, "configmap.yaml"), configmapYAML("hello"))
}

func configmapYAML(v string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\ndata:\n  greeting: " + v + "\n"
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRun_FailedConsumerTracksNewRepo(t *testing.T) {
	tmp := t.TempDir()
	owner := buildAppNamed(t, tmp, "team-a", "seed")
	consumer := consumerApp(t, tmp, "api-b", "team-a")
	manifest := filepath.Join(consumer.Path, "deployment.yaml")
	writeFile(t, manifest, strings.ReplaceAll(consumerDeploymentYAML, "seed:manifest", "proxy:manifest"))
	apps := []config.App{owner, consumer}
	sinks := appObjectSinks{"team-a": {}, "api-b": {}}
	idle := &idleRecorder{}
	logs := &logCapture{}
	syncFn := func(ctx context.Context, app string, objs []*unstructured.Unstructured) (SyncStats, error) {
		stats, err := sinks.sync(ctx, app, objs)
		if app == consumer.Name && len(sinks[app].synced()) == 2 {
			return stats, errors.New("induced failure")
		}
		return stats, err
	}
	startTestLoop(t, apps, syncFn, Options{
		Build: (&fakeBuilder{}).build, Debounce: 10 * time.Millisecond, RetryBase: time.Hour,
		NeededBuilds: neededBuildsForApps(apps), OnIdle: idle.onIdle,
		Log: funcr.New(logs.write, funcr.Options{}),
	})
	waitFor(t, func() bool { return idle.count() == 1 })
	writeFile(t, manifest, consumerDeploymentYAML)
	waitFor(t, func() bool { return logs.has("api-b: sync failed") })
	writeFile(t, filepath.Join(owner.Build[0].Context, "main.go"), "package main // changed\n")
	waitFor(t, func() bool { return len(sinks[consumer.Name].synced()) >= 3 })
	if got := sinks[consumer.Name].synced(); !slices.Equal(got, []string{"proxy:manifest", "seed:ksync-000000000001", "seed:ksync-000000000002"}) {
		t.Errorf("consumer sync attempts = %v", got)
	}
}

func TestRejectedPatchStopsDeploy(t *testing.T) {
	app := consumerApp(t, t.TempDir(), "api-b")
	app.Patches = []config.Patch{{Target: config.PatchTarget{Kind: "Deployment", Name: "api-b"}, Patch: `[{"op":"test","path":"/metadata/name","value":"other"}]`}}
	var cause error
	rn := runner{
		renderer: render.New(render.Options{}),
		onError:  func(_ string, err error) { cause = err },
		syncFn: func(context.Context, string, []*unstructured.Unstructured) (SyncStats, error) {
			t.Fatal("rejected patch reached sync")
			return SyncStats{}, nil
		},
	}
	result := rn.runDeploy(t.Context(), app, nil, false)
	if result.err == nil || cause != result.err {
		t.Errorf("deploy error = %v, reported %v", result.err, cause)
	}
}
