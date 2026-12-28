package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/motoki317/ksync/internal/engine"
	"github.com/motoki317/ksync/internal/render"
)

// Helm checks ownership even on a server dry run, but ksync manages the resources itself.
const helmLookupWrapper = `#!/bin/sh
if [ -n "$KSYNC_HELM_UNAVAILABLE" ]; then
	printf 'cannot render Helm charts: %s\n' "$KSYNC_HELM_UNAVAILABLE" >&2
	exit 1
fi
if [ "$1" = template ]; then
	set -- "$@" --dry-run=server --take-ownership --kube-context "$KSYNC_KUBE_CONTEXT"
fi
exec "$KSYNC_HELM" "$@"
`

func renderOptions(kubeContext string) (render.Options, func(), error) {
	var opts render.Options
	var unavailable string
	helm, err := exec.LookPath("helm")
	if err != nil {
		unavailable = "helm not found on PATH; install Helm"
	} else {
		opts.APIVersions, opts.KubeVersion, err = engine.DiscoverCapabilities(kubeContext)
		if err != nil {
			unavailable = fmt.Sprintf("reading cluster capabilities: %v; check that the cluster is reachable", err)
		}
	}
	return setupHelm(kubeContext, helm, opts, unavailable)
}

func setupHelm(kubeContext, helm string, opts render.Options, unavailable string) (render.Options, func(), error) {
	for key, value := range map[string]string{
		"KSYNC_HELM":             helm,
		"KSYNC_KUBE_CONTEXT":     kubeContext,
		"KSYNC_HELM_UNAVAILABLE": unavailable,
	} {
		if err := os.Setenv(key, value); err != nil {
			return render.Options{}, nil, err
		}
	}
	dir, err := os.MkdirTemp("", "ksync-helm-")
	if err != nil {
		return render.Options{}, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	opts.HelmLookupCommand = filepath.Join(dir, "helm")
	if err := os.WriteFile(opts.HelmLookupCommand, []byte(helmLookupWrapper), 0700); err != nil {
		cleanup()
		return render.Options{}, nil, err
	}
	// Defer errors until kustomize actually invokes Helm, including in a nested base.
	opts.HelmCommand = helm
	if unavailable != "" {
		opts.HelmCommand = opts.HelmLookupCommand
	}
	return opts, cleanup, nil
}
