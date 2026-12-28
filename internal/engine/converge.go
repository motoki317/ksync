package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
)

const (
	retryBase = time.Second
	retryCap  = 30 * time.Second
)

// The cache can lag a successful apply. Wait before reapplying and back off
// if the resource stays missing.
const (
	missingReapplyPolls = 3
	missingReapplyMax   = 30
)

type RetryEvent struct {
	// NextDelay is the backoff ksync waits before the next attempt. Zero on a
	// Recovered event.
	NextDelay time.Duration
	// Reason is the full failure summary used to deduplicate retry reports. It is empty on recovery.
	Reason string
	// Recovered marks the first clean apply after a failure streak.
	Recovered bool
	// Retries counts failed attempts in this sync, including the current failure.
	Retries int
}

type convergence struct {
	base, ceiling time.Duration
	streak        int
	retries       int
	prev          map[string]struct{}
	lastReason    string
}

func newConvergence(base, ceiling time.Duration) *convergence {
	return &convergence{base: base, ceiling: ceiling}
}

func (c *convergence) fail(keys []string, reason string) time.Duration {
	set := keySet(keys)
	if c.retries > 0 && strictSubset(set, c.prev) {
		c.streak = 1
	} else {
		c.streak++
	}
	c.prev = set
	c.retries++
	if reason != "" {
		c.lastReason = reason
	}
	return backoffDelay(c.base, c.ceiling, c.streak)
}

func backoffDelay(base, ceiling time.Duration, streak int) time.Duration {
	d := base
	for i := 1; i < streak; i++ {
		d *= 2
		if d >= ceiling {
			return ceiling
		}
	}
	if d > ceiling {
		return ceiling
	}
	return d
}

func keySet(keys []string) map[string]struct{} {
	m := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		m[k] = struct{}{}
	}
	return m
}

func strictSubset(a, b map[string]struct{}) bool {
	if len(a) >= len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

// A failed hook can report Synced, while a failed validator can leave HookPhase empty.
// Both count as failures even if retry does not need to strip the result.
func failedResult(r common.ResourceSyncResult) bool {
	return r.Status == common.ResultCodeSyncFailed || (r.HookPhase.Completed() && !r.HookPhase.Successful())
}

// The engine short-circuits on completed, unsuccessful tasks. An empty HookPhase
// is already pending, and keeping successful tasks prevents them from rerunning.
func stripFailedResults(results []common.ResourceSyncResult) []common.ResourceSyncResult {
	var out []common.ResourceSyncResult
	for _, r := range results {
		if r.HookPhase.Completed() && !r.HookPhase.Successful() {
			continue
		}
		out = append(out, r)
	}
	return out
}

func stripResultKeys(results []common.ResourceSyncResult, keys []string) []common.ResourceSyncResult {
	if len(keys) == 0 {
		return results
	}
	drop := keySet(keys)
	var out []common.ResourceSyncResult
	for _, r := range results {
		if _, ok := drop[r.ResourceKey.String()]; ok {
			continue
		}
		out = append(out, r)
	}
	return out
}

// The engine can report a task failure in the results rather than the operation error.
func operationFailed(phase common.OperationPhase, results []common.ResourceSyncResult) bool {
	if phase == common.OperationError || phase == common.OperationFailed {
		return true
	}
	for _, r := range results {
		if failedResult(r) {
			return true
		}
	}
	return false
}

func failureMessage(message string) string {
	const dryRun = "error calculating server side diff: serverSideDiff error: error running server side apply in dryrun mode for resource "
	if rest, ok := strings.CutPrefix(message, dryRun); ok {
		if _, cause, ok := strings.Cut(rest, ": "); ok {
			message = cause
		}
	}
	// Kubectl can include entire Secrets between the patch summary and its cause.
	if !strings.Contains(message, "creating patch with:") && !strings.Contains(message, "error when applying patch:") {
		return message
	}
	const marker = "\nfor: "
	if i := strings.LastIndex(message, marker); i >= 0 {
		message = message[i+len(marker):]
	}
	line, _, _ := strings.Cut(message, "\n")
	return line
}

func failureReason(message string, results []common.ResourceSyncResult) string {
	var lines []string
	for _, r := range results {
		if failedResult(r) {
			lines = append(lines, fmt.Sprintf("%s: %s", r.ResourceKey.String(), failureMessage(r.Message)))
		}
	}
	if len(lines) > 0 {
		return strings.Join(lines, "; ")
	}
	return failureMessage(message)
}

func failedResultKeys(results []common.ResourceSyncResult) []string {
	var keys []string
	for _, r := range results {
		if failedResult(r) {
			keys = append(keys, r.ResourceKey.String())
		}
	}
	return keys
}

func hasMissing(pending []ResourceStatus) bool {
	for _, p := range pending {
		if p.Status == "Missing" {
			return true
		}
	}
	return false
}

func missingKeys(pending []ResourceStatus) []string {
	var keys []string
	for _, p := range pending {
		if p.Status == "Missing" {
			k := p.key()
			keys = append(keys, k.String())
		}
	}
	return keys
}

type missingReapply struct {
	polls, budget int
}

func newMissingReapply() *missingReapply {
	return &missingReapply{budget: missingReapplyPolls}
}

func (m *missingReapply) due() bool {
	m.polls++
	if m.polls < m.budget {
		return false
	}
	m.polls = 0
	m.budget = min(m.budget*2, missingReapplyMax)
	return true
}

func (m *missingReapply) reset() {
	m.polls, m.budget = 0, missingReapplyPolls
}

func interruptibleWait(ctx context.Context, d time.Duration, onDone func() error) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return onDone()
	case <-t.C:
		return nil
	}
}

func retryNoun(n int) string {
	if n == 1 {
		return "retry"
	}
	return "retries"
}
