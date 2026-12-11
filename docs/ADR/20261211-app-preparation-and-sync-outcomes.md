---
date: "2026-12-11"
status: "accepted"
---

# Context

`render`, `images`, `diff`, `sync`, and `watch` must agree on what an app's patches produce.
Only `sync` and `watch` deploy supplied images. Their reports need counts and failure details,
not the gitops-engine result types.

# Decision

`internal/render` owns the preparation order. `RenderApp` renders with the app's Helm mode and
applies its patches. `PrepareDeploy` then lets a caller observe the patched repositories before
image injection can rename them. Watch retains that observation even if sync fails: a subsequent
build of a newly referenced image must wake the consumer rather than wait for its retry timer.

`internal/engine` translates sync results, including partial results on error, into an `Outcome`.
The CLI formats the counts and ordered failures. Degraded health stays separate from apply failure.

# Consequences and alternatives

A new gitops-engine result code needs interpretation in one package. An alias would still expose
upstream fields to callers. Sharing the whole deploy loop would also share policy that differs:
one-shot sync cancels siblings on failure, while watch backs off and retries. Both keep their own
scheduling, cancellation, diagnostics, and reporting.
