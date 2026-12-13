# ADR-0007: DSPy learning sidecar (maestro-only, offline)

- Status: approved by the owner 2026-12-13 as an experiment; pipeline
  implemented on `feat/dspy-learning-sidecar`. No learning claim until
  real labeled traces exist in sufficient volume.
- Source: owner approval 2026-12-13 05:54 (merge + run local repo code
  and tests), ADR-0004 (Go stack), ADR-0006 (signed updates).

## Context

The maestro composes every `task.assign` brief. Whether brief quality
affects first-pass acceptance, repair rounds, duration, and
sensitivity-classification correctness is measurable from maestro
metadata — but only once real tasks execute through the bridge and
reach review. The bridge itself must stay Go, standard-library-first,
with no ML dependency in the runtime or member accounts.

## Decision

1. **Python DSPy sidecar at the maestro only** (`sidecar/`), offline
   batches, never imported by the Go runtime, never at execution time.
2. **Read-only, metadata-only export** from the maestro DB
   (`mode=ro`, column allowlist, hashed task refs). No titles, brief
   text, member names, or other raw client records. Outcome labels
   derive from `review_rounds.state` (the column every decided round
   writes); `review_rounds.decision` is tie-break/owner only and
   stays `''` on unanimous decisions — deriving labels from it
   produced zero labeled examples from a real-shaped DB (fixed
   2026-12-13, regression-tested on verbatim-schema fixtures).
3. **One template first**: `task.assign` brief composition.
   Demonstrations only from first-pass-accepted assignments; offline
   rubric proxy for compile, outcome metric for post-deployment
   judgment (shadow/A-B).
4. **Metric**: first-pass accept, repair rounds, duration,
   sensitivity-classification correctness (under-classification
   direction; see `sidecar/README.md` for weights and limits).
5. **Return via review + signed update** (`internal/update`), never a
   silent in-place edit; the sidecar refuses to write into `skill/`
   or `prompts/`.
6. **Hard budget caps enforced in code** (default 200 calls / US$5
   estimated per run, charged before each LM call; abort on excess).
   No API keys in the repo; real LM config from environment only,
   behind an explicit flag.
7. **Synthetic data labeled** until real traces suffice; sample-size
   gate (≈358 labeled assignments/arm to detect +10pp first-pass at
   a 0.60 baseline) before any improvement claim.
8. **dspy-go deferred**: compare later only if real-trace gains are
   proven and the Python venv becomes the bottleneck (table in
   `sidecar/README.md`).

## Consequences

- A Python venv lives on the maestro account only; members and the Go
  binaries are untouched.
- The experiment can produce candidates but cannot deploy them; the
  signed-update path and human review remain the only route to members.
- Until labeled real volume reaches the sample-size gate, the sidecar
  runs measure-only and candidates are unproven by construction.
