package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/motoki317/ksync/internal/engine"
	"github.com/motoki317/ksync/internal/ui"
)

const diagnoseTimeout = 15 * time.Second

func reportSyncDiagnostics(eng *engine.Engine, w io.Writer, out ui.Colors, app, namespace string, objs []*unstructured.Unstructured, err error, userInterrupted bool) {
	if !shouldDiagnose(err, userInterrupted) {
		return
	}
	// The sync context has expired. Give diagnostic reads their own deadline.
	ctx, cancel := context.WithTimeout(context.Background(), diagnoseTimeout)
	defer cancel()
	lines := eng.Diagnose(ctx, app, namespace, objs)
	if len(lines) == 0 {
		return
	}
	var b strings.Builder
	b.WriteString(out.Bold("Diagnostics") + " " + out.Dim("— "+app+" did not become healthy") + "\n")
	for _, ln := range lines {
		b.WriteString(ln + "\n")
	}
	ui.WriteLine(ui.SectionPipeline, w, b.String())
}

func shouldDiagnose(err error, userInterrupted bool) bool {
	var te *engine.TimeoutError
	if errors.As(err, &te) {
		return true
	}
	return userInterrupted && errors.Is(err, context.Canceled)
}
