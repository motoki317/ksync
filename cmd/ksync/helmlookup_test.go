package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/render"
)

const chartDir = "../../internal/render/testdata/helm-app"

func TestHelmTemplateFlags(t *testing.T) {
	dir := t.TempDir()
	const fakeHelm = `#!/bin/sh
if [ "$*" = "version --short" ]; then echo v3.17.0; exit; fi
printf '%s\n' "$@" >&2
exit 1
`
	path := filepath.Join(dir, "helm")
	if err := os.WriteFile(path, []byte(fakeHelm), 0700); err != nil {
		t.Fatal(err)
	}
	opts, cleanup, err := setupHelm("prod-cluster", path, render.Options{
		KubeVersion: "1.30.2", APIVersions: []string{"policy/v1", "policy/v1/PodDisruptionBudget"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	r := render.New(opts)
	for _, field := range []string{"", "helmLookup: true"} {
		cfg, err := config.Parse([]byte("allowedContexts: [prod-cluster]\napps:\n  - path: "+chartDir+"\n    "+field+"\n"), ".")
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.RenderApp(cfg.Apps[0], nil)
		if err == nil {
			t.Fatal("want template arguments on stderr")
		}
		args := strings.Join(strings.Fields(err.Error()), " ")
		for _, want := range []string{"template api-b", "--kube-version 1.30.2", "--api-versions policy/v1 ", "--api-versions policy/v1/PodDisruptionBudget"} {
			if !strings.Contains(args, want) {
				t.Errorf("%q missing %q", args, want)
			}
		}
		for _, flag := range []string{"--dry-run=server", "--take-ownership", "--kube-context prod-cluster"} {
			if strings.Contains(args, flag) != (field != "") {
				t.Errorf("%q: unexpected lookup flags: %q", field, args)
			}
		}
	}
}

func TestHelmUnavailableOnlyFailsCharts(t *testing.T) {
	t.Setenv("KUBECONFIG", os.DevNull)
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, want := range []string{"helm not found on PATH", "reading cluster capabilities"} {
		if want == "reading cluster capabilities" {
			if err := os.WriteFile(filepath.Join(dir, "helm"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		opts, cleanup, err := renderOptions("prod-cluster")
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		r := render.New(opts)
		for _, lookup := range []bool{false, true} {
			if _, err := r.Render("../../internal/render/testdata/plain", lookup); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Render(chartDir, lookup); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("helmLookup=%t: want %q, got %v", lookup, want, err)
			}
		}
	}
}
