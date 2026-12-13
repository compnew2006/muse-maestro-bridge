# DSPy Learning Sidecar

Offline, maestro-only experiment: learn from finished assignment traces
whether the one brief template the maestro uses for `task.assign` can be
improved, measured by review outcomes — not by vibes.

Status: **experiment**. The pipeline is built and tested; there are not
yet enough real traces to claim any learning. Initial measurement below
is on labeled synthetic data and proves plumbing only.

## Architecture

```
maestro SQLite DB (read-only)                sidecar (Python, maestro only)
┌─────────────────────────────┐   export    ┌──────────────────────────────┐
│ tasks / review_rounds /     │ ──────────▶ │ examples.jsonl (metadata     │
│ audit (kind+subject only)   │  allowlist  │ only, hashed task refs)      │
└─────────────────────────────┘             │        │                     │
                                            │   measure ──▶ outcome report │
                                            │        │                     │
                                            │   optimize (DSPy, budget-    │
                                            │   capped) ──▶ candidate/     │
                                            │     template.txt+manifest    │
                                            └──────────────┬───────────────┘
                                                           │ human review
                                                           ▼
                              signed update (internal/update) ──▶ members
                              (never a silent in-place template edit)
```

Boundaries, enforced in code and tests:

- **Maestro only, offline batches.** The Go runtime never imports this;
  nothing here runs at task-execution time. Members never see it.
- **Read-only export.** SQLite `mode=ro` + `PRAGMA query_only`; writes
  fail at the database. Column allowlist: categorical features and
  outcome labels only.
- **No raw client records.** Titles, brief payloads, classification
  reasons, member names, envelope IDs, and audit details never leave
  the DB. Task IDs export as truncated SHA-256 refs. The schema
  rejects forbidden fields on load, so a hand-edited JSONL cannot
  smuggle them back in.
- **One template first.** Only the `task.assign` brief composition
  (goal / scope_of_work / deliverable / classification_reason). Review
  requests, memory answers, and install prompts are out of scope until
  this one proves value on real traces.
- **Candidates return via review + signed update.** The sidecar writes
  a candidate artifact directory and refuses to write into `skill/` or
  `prompts/`. An approved template ships inside the existing Ed25519
  signed-update manifest (`internal/update`); members refuse unsigned,
  tampered, or downgrading updates. No silent template change.
- **No keys in the repo.** A real LM is configured from environment
  variables on the maestro account at run time (below), and only with
  an explicit `--allow-lm-calls` flag.

## Metric

Per labeled assignment (one that reached review):

```
score = 0.45·first_pass_accept
      + 0.25·(1 − repair_rounds/3)
      + 0.15·duration_score        (log-scaled; 1h≈1, 24h≈0.5)
      + 0.15·classification_correct (no later sensitivity raise)
```

First-pass acceptance is the primary signal; repair rounds are its
graded form; duration and sensitivity correctness are guards.
Classification accuracy is always reported separately: a candidate that
trades sensitivity correctness for speed must not win, and review must
reject it regardless of composite score. Note the observable direction
only: under-classification corrected later (audit
`task.sensitivity_raised`). Over-classification is not measurable from
maestro metadata.

Offline compile-time scoring cannot execute a generated brief, so DSPy
optimizes against a structural rubric (sections present within bridge
byte caps, explicit scope bounds/stop condition, reviewer-verifiable
deliverable, justified classification) with demonstrations drawn only
from first-pass-accepted assignments. The rubric is a proxy; the
outcome metric above judges a candidate only after deployment, in
shadow/A-B on real tasks.

## Cost and call caps (enforced, not just documented)

Defaults: **200 LM calls, US$5.00 estimated spend per run**, at a
conservative US$0.02/call estimate when token usage is unknown. Every
LM call is charged *before* it is made (the LM object is wrapped;
DSPy callbacks were tested and swallow exceptions, so they cannot
enforce a cap). Exceeding either cap aborts the run mid-flight. Caps
are CLI flags (`--max-calls`, `--max-usd`); the values used and the
spend ledger land in the candidate manifest. Export, synth, and
measure make zero LM calls.

## Operation

Python 3.11+ standard library for export/synth/measure/tests; DSPy
only for `optimize`:

```sh
cd ~/workspace/muse-maestro-bridge
python3 -m venv /tmp/dspy-venv && /tmp/dspy-venv/bin/pip install -r sidecar/requirements.txt

# 1. Export a metadata-only sample from the maestro DB (read-only):
PYTHONPATH=sidecar python3 -m dspy_learning.cli export \
  --db /path/to/maestro.db --out examples.jsonl

# 2. Measure outcomes and sample-size needs:
PYTHONPATH=sidecar python3 -m dspy_learning.cli measure --in examples.jsonl

# 3a. Compile a candidate offline (DummyLM; plumbing proof, labeled):
PYTHONPATH=sidecar /tmp/dspy-venv/bin/python -m dspy_learning.cli optimize \
  --in examples.jsonl --out candidate-1/

# 3b. Compile with a real LM (environment config only, explicit flag):
export DSPY_LEARNING_MODEL="provider/model"
export DSPY_LEARNING_API_KEY_ENV="MY_PROVIDER_API_KEY"   # name only
PYTHONPATH=sidecar /tmp/dspy-venv/bin/python -m dspy_learning.cli optimize \
  --in examples.jsonl --out candidate-2/ --allow-lm-calls \
  --max-calls 200 --max-usd 5.00

# Tests (DSPy tests skip cleanly without dspy installed):
PYTHONPATH=sidecar python3 -m unittest discover -s sidecar/tests -v
PYTHONPATH=sidecar /tmp/dspy-venv/bin/python -m unittest discover -s sidecar/tests -v
```

Optimizers: `bootstrap` (BootstrapFewShot, default; demonstrations
from first-pass-accepted assignments) and `mipro` (MIPROv2 light;
searches instructions too, spends more calls, same caps).

Synthetic data for pipeline testing while real traces are scarce —
always labeled `synthetic: true` in rows, reports, and manifests:

```sh
PYTHONPATH=sidecar python3 -m dspy_learning.cli synth --n 240 --out synthetic.jsonl
```

## Initial measurement (2026-12-13, updated) and the blocker

There is no maestro database with real assignment traces in this
workspace yet (the live trial proved transport/wake; task content
execution through the bridge is not yet proven, so labeled review
outcomes do not exist). That is the blocker: **the pipeline is ready,
the evidence is not.**

**Export defect found and fixed in this update.** The first export
derived first-pass acceptance from `review_rounds.decision`. In the
real schema that column stays `''` for a unanimous-quorum decision —
it is set only for a maestro tie-break, an owner decision, or a
sensitivity-lowering re-decision (`internal/store/reviews.go`). The
outcome of every decided round is in `review_rounds.state`
(`accepted` / `repair` / `rejected` / `escalated_owner`). Export from
a real-shaped database therefore produced **zero labeled examples**;
the original test fixture invented `state='closed'` +
`decision='accept'` rows the Go store never writes, which masked it.
Labels now come from the first round that reached a verdict
(undecided `open`/`tie_break` and verdict-less `cancelled`/
`superseded` rounds are skipped), repair count is labeled only once
a review has decided, and duration is created→final outcome (None
while in flight, so a mid-repair task is not flattered). Tests now
use the verbatim maestro DDL and Go-shaped rows, including a
240-task synthetic DB exported through the real path.

Updated initial run — 240 synthetic tasks (seed 20261213) written to
a real-schema maestro DB (`synthetic.make_synthetic_maestro_db`),
then exported and measured through the production export path.
Plumbing proof only, no learning claim; note the exported rows carry
`source="maestro-export"` because the DB is real-shaped, so this
measurement must be cited as synthetic-DB, never as real traces:

```
examples: 240 total, 240 labeled (reached review)
first-pass accept rate: 0.592
mean repair rounds: 0.617
median duration seconds: 18955
sensitivity classification accuracy (no later raise): 0.954
mean composite score: 0.700
```

(Repair mean is lower than the earlier direct-synthetic figure
because the real store caps `tasks.repair_rounds` at 2 — a third
repair verdict escalates to the owner — and escalated tasks have no
final duration yet.)

Offline compile (DummyLM) on the exported examples bootstrapped 4
demonstrations from 142 first-pass examples, 4 LM calls charged
against the budget, candidate + manifest written.

Reproduce:

```sh
PYTHONPATH=sidecar python3 - <<'PY'
from dspy_learning import metrics, synthetic
from dspy_learning.export import export_examples
synthetic.make_synthetic_maestro_db("/tmp/synth-maestro.db", n=240)
print(metrics.measure(export_examples("/tmp/synth-maestro.db")).render())
PY
```

**Sample size needed:** to detect a +10 percentage-point first-pass
improvement from the observed 0.592 baseline at alpha 0.05, power
0.80, needs **≈360 labeled assignments per arm** (baseline and
candidate). Until real labeled volume is in that range, run the
sidecar in measure-only mode and treat any candidate as unproven.
`measure` prints the requirement for the observed baseline.

## Experiment limits

- Synthetic results prove plumbing, never learning. Manifests and
  reports carry provenance so the two cannot be confused.
- The rubric proxy can be gamed by verbose, marker-stuffed briefs;
  only post-deployment outcome measurement counts.
- Features are categorical only (sensitivity, side-effect class, mode,
  sensitive-action categories, deadline, attempt). Without brief text,
  demonstrations teach structure, not domain content. Exporting brief
  text would need a separate owner decision and redaction design; it
  is deliberately not built.
- Small samples overfit: with few dozen labeled tasks, bootstrap
  demos memorize noise. The sample-size gate above is the guard.
- Sensitivity correctness measures under-classification only.

## Later comparison: dspy-go

A Go port (dspy-go or similar) was considered and deferred, to be
compared once the experiment shows value on real traces:

| | DSPy (Python, now) | dspy-go (later candidate) |
|---|---|---|
| Optimizers | BootstrapFewShot, MIPROv2, mature | younger; verify optimizer parity first |
| Runtime fit | sidecar process, maestro-only; Go binaries untouched | could embed in maestro binary — but learning must stay offline/batch, so embedding buys little |
| Dependency risk | Python venv on maestro account only | Go module in the bridge supply chain |
| Verdict | correct for the experiment | revisit only if (a) real-trace gains are proven and (b) operating a Python venv becomes the bottleneck |

Decision record: `docs/adr/0007-dspy-learning-sidecar.md`.
