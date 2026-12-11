package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/motoki317/ksync/internal/engine"
)

func executeKsync(t *testing.T, args ...string) error {
	t.Helper()
	root := newRootCmd()
	root.SetArgs(args)
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	return root.Execute()
}

func TestRunWatch_DefinesImageFlag(t *testing.T) {
	if newWatchCmd().Flags().Lookup("image") == nil {
		t.Error("watch does not define --image; want it accepted (takeover semantics)")
	}
}

func TestRunWatch_AcceptsEnvOverrides(t *testing.T) {
	cfgPath := writeMinimalConfig(t)
	t.Setenv(overrideEnv, "not-an-assignment")

	err := executeKsync(t, "watch", "-f", cfgPath)
	if err == nil || !strings.Contains(err.Error(), "invalid override") {
		t.Fatalf("watch did not parse KSYNC_IMAGE_OVERRIDES as sync does: err = %v", err)
	}
	if strings.Contains(err.Error(), "does not accept image overrides") {
		t.Errorf("watch still rejects overrides wholesale: %v", err)
	}
}

func TestWaitingTail(t *testing.T) {
	rs := func(kind, name string) engine.ResourceStatus {
		return engine.ResourceStatus{Kind: kind, Name: name, Status: "Progressing"}
	}
	cases := []struct {
		name    string
		pending []engine.ResourceStatus
		want    string
	}{
		{"none", nil, "waiting for health  0 not ready"},
		{"one", []engine.ResourceStatus{rs("Deployment", "api")}, "waiting for health  1 not ready: Deployment/api"},
		{
			"overflow",
			[]engine.ResourceStatus{rs("Deployment", "api"), rs("StatefulSet", "db"), rs("Job", "migrate"), rs("Pod", "worker")},
			"waiting for health  4 not ready: Deployment/api, StatefulSet/db, Job/migrate, +1",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := waitingTail(c.pending); got != c.want {
				t.Errorf("waitingTail = %q, want %q", got, c.want)
			}
		})
	}
}

func writeMinimalConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	appDir := filepath.Join(dir, "apps", "api-b")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "kustomization.yaml"), []byte("resources: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "ksync.yaml")
	if err := os.WriteFile(cfgPath, []byte("allowedContexts: [docker-desktop]\napps:\n  - path: apps/api-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}
