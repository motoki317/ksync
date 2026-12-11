package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fakeHelm(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "fake-helm")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func runWrapper(t *testing.T, args ...string) []string {
	t.Helper()
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "helm")
	if err := os.WriteFile(wrapper, []byte(helmLookupWrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(wrapper, args...)
	cmd.Env = append(os.Environ(), "KSYNC_HELM="+fakeHelm(t), "KSYNC_KUBE_CONTEXT=dev-ctx")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("wrapper %v: %v", args, err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

func TestHelmLookupWrapper_TemplateGetsLiveFlags(t *testing.T) {
	got := runWrapper(t, "template", "ns", "chart", "--namespace", "ns-system")
	want := []string{"template", "ns", "chart", "--namespace", "ns-system", "--dry-run=server", "--take-ownership", "--kube-context", "dev-ctx"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("template args:\n got %v\nwant %v", got, want)
	}
}

func TestHelmLookupWrapper_OtherSubcommandsPassThrough(t *testing.T) {
	// Kustomize also probes the version and pulls charts. Only template takes live flags.
	for _, sub := range [][]string{{"version", "--short"}, {"pull", "chart", "--version", "1.0.0"}} {
		got := runWrapper(t, sub...)
		if strings.Join(got, " ") != strings.Join(sub, " ") {
			t.Errorf("%q rewritten to %v; pass-through expected", sub, got)
		}
	}
}

func TestHelmLookupWrapper_TemplateGetsCapabilityFlags(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "helm")
	if err := os.WriteFile(wrapper, []byte(helmLookupWrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	apiFile := filepath.Join(dir, "api-versions")
	if err := os.WriteFile(apiFile, []byte("policy/v1\npolicy/v1/PodDisruptionBudget\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(wrapper, "template", "chart")
	cmd.Env = append(os.Environ(),
		"KSYNC_HELM="+fakeHelm(t),
		"KSYNC_KUBE_CONTEXT=dev-ctx",
		"KSYNC_KUBE_VERSION=v1.30.2",
		"KSYNC_API_VERSIONS="+apiFile,
	)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("wrapper: %v", err)
	}
	got := strings.Join(strings.Fields(string(out)), " ")
	for _, want := range []string{
		"--kube-version v1.30.2",
		"--api-versions policy/v1",
		"--api-versions policy/v1/PodDisruptionBudget",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("template args %q missing %q", got, want)
		}
	}
}

func TestHelmLookupWrapper_UnavailableRefusesCharts(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "helm")
	if err := os.WriteFile(wrapper, []byte(helmLookupWrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(wrapper, "template", "chart")
	cmd.Env = append(os.Environ(), "KSYNC_HELM_UNAVAILABLE=helm not found on PATH")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("wrapper succeeded; want a non-zero exit when helm is unavailable.\noutput: %s", out)
	}
	for _, want := range []string{"cannot render helm charts", "helm not found on PATH", "--offline-render"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("error output %q missing %q", out, want)
		}
	}
}

func TestHelmNoLookupWrapper_TemplateDropsServerDryRunKeepsCaps(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "helm")
	if err := os.WriteFile(wrapper, []byte(helmNoLookupWrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	apiFile := filepath.Join(dir, "api-versions")
	if err := os.WriteFile(apiFile, []byte("policy/v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(wrapper, "template", "chart")
	cmd.Env = append(os.Environ(),
		"KSYNC_HELM="+fakeHelm(t),
		"KSYNC_KUBE_CONTEXT=dev-ctx",
		"KSYNC_KUBE_VERSION=v1.30.2",
		"KSYNC_API_VERSIONS="+apiFile,
	)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("wrapper: %v", err)
	}
	got := strings.Join(strings.Fields(string(out)), " ")
	for _, want := range []string{"template chart", "--kube-version v1.30.2", "--api-versions policy/v1"} {
		if !strings.Contains(got, want) {
			t.Errorf("template args %q missing %q", got, want)
		}
	}
	for _, banned := range []string{"--dry-run=server", "--take-ownership", "--kube-context"} {
		if strings.Contains(got, banned) {
			t.Errorf("client-render template args %q must not contain %q", got, banned)
		}
	}
}

func TestHelmNoLookupWrapper_UnavailableRefusesCharts(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "helm")
	if err := os.WriteFile(wrapper, []byte(helmNoLookupWrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(wrapper, "template", "chart")
	cmd.Env = append(os.Environ(), "KSYNC_HELM_UNAVAILABLE=reading cluster capabilities: timeout")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("wrapper succeeded; want non-zero exit when the cluster is unavailable.\noutput: %s", out)
	}
	if !strings.Contains(string(out), "cannot render helm charts") {
		t.Errorf("error output %q missing the refusal message", out)
	}
}

func TestRenderOptions_OfflineUsesPlainHelm(t *testing.T) {
	opts, cleanup, err := renderOptions("dev-ctx", true)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	// Offline rendering uses plain Helm to match kustomize build byte for byte.
	if opts.HelmCommand != "" {
		t.Errorf("offline render set HelmCommand=%q; want empty", opts.HelmCommand)
	}
}
