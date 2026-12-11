package main

import (
	"fmt"
	"strings"

	"github.com/motoki317/ksync/internal/engine"
	"github.com/motoki317/ksync/internal/ui"
)

func deployWait(deploy *ui.Stage) func([]engine.ResourceStatus) {
	return func(pending []engine.ResourceStatus) {
		deploy.SetTail(waitingTail(pending))
	}
}

func waitingTail(pending []engine.ResourceStatus) string {
	const show = 3
	tail := fmt.Sprintf("waiting for health  %d not ready", len(pending))
	if len(pending) == 0 {
		return tail
	}
	names := make([]string, 0, show)
	for i, p := range pending {
		if i >= show {
			break
		}
		names = append(names, p.ShortName())
	}
	tail += ": " + strings.Join(names, ", ")
	if len(pending) > show {
		tail += fmt.Sprintf(", +%d", len(pending)-show)
	}
	return tail
}

func deployRetry(deploy *ui.Stage, c ui.Colors, app string, prog *progress) func(engine.RetryEvent) {
	prog.recordRetries(app, 0)
	var lastReason string
	return func(ev engine.RetryEvent) {
		prog.recordRetries(app, ev.Retries)
		if ev.Recovered {
			deploy.SetTailQuiet("")
			deploy.Event(c.Green("✓"), retryLine(ev))
			lastReason = ""
			return
		}
		deploy.SetTailQuiet(retryTail(ev))
		if ev.Reason != lastReason {
			lastReason = ev.Reason
			deploy.Event(c.Yellow("⚠"), retryLine(ev))
		}
	}
}

func retryLine(ev engine.RetryEvent) string {
	if ev.Recovered {
		return fmt.Sprintf("apply recovered after %d %s", ev.Retries, retryNoun(ev.Retries))
	}
	return fmt.Sprintf("apply failed (attempt %d, retrying in %s): %s", ev.Attempt, ev.NextDelay, ev.Reason)
}

func retryTail(ev engine.RetryEvent) string {
	return fmt.Sprintf("retrying after apply failure (attempt %d, next in %s)", ev.Attempt, ev.NextDelay)
}

func withRetryCount(summary string, retries int) string {
	if retries <= 0 {
		return summary
	}
	suffix := fmt.Sprintf("(%d %s)", retries, retryNoun(retries))
	if summary == "" {
		return suffix
	}
	return summary + "  " + suffix
}

func retryNoun(n int) string {
	if n == 1 {
		return "retry"
	}
	return "retries"
}
