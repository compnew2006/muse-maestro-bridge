"""CLI for the DSPy learning sidecar (maestro-only, offline batches).

    python -m dspy_learning.cli export  --db maestro.db --out examples.jsonl
    python -m dspy_learning.cli synth   --n 240 --out synthetic.jsonl
    python -m dspy_learning.cli measure --in examples.jsonl
    python -m dspy_learning.cli optimize --in examples.jsonl --out candidate/
    python -m dspy_learning.cli optimize --in examples.jsonl --out candidate/ \
        --allow-lm-calls        # real LM, from environment only

Real LM configuration comes from the environment on the maestro
account, never from the repo:
    DSPY_LEARNING_MODEL        e.g. "openai/gpt-4o-mini" (provider/model)
    DSPY_LEARNING_API_KEY_ENV  name of the env var holding the API key
Without --allow-lm-calls, optimize uses the offline DummyLM and the
candidate is labeled a plumbing proof. Budget caps (--max-calls,
--max-usd) are enforced per LM call; see budget.py.
"""

from __future__ import annotations

import argparse
import os
import sys

from . import metrics, synthetic
from .budget import DEFAULT_MAX_CALLS, DEFAULT_MAX_USD, Budget, BudgetExceeded
from .candidate import write_candidate
from .export import export_examples
from .program import DSPyUnavailable, compile_candidate, dummy_lm
from .schema import load_jsonl, write_jsonl


def _real_lm():
    model = os.environ.get("DSPY_LEARNING_MODEL", "").strip()
    key_env = os.environ.get("DSPY_LEARNING_API_KEY_ENV", "").strip()
    if not model or not key_env:
        raise SystemExit(
            "--allow-lm-calls needs DSPY_LEARNING_MODEL and "
            "DSPY_LEARNING_API_KEY_ENV set in the environment"
        )
    api_key = os.environ.get(key_env, "")
    if not api_key:
        raise SystemExit(f"environment variable {key_env} is not set")
    import dspy

    # The key value is passed to the LM client only; it is never
    # printed, logged, or written to the candidate manifest.
    return dspy.LM(model, api_key=api_key), model


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="dspy-learning")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p = sub.add_parser("export", help="read-only export from maestro DB")
    p.add_argument("--db", required=True)
    p.add_argument("--out", required=True)
    p.add_argument("--limit", type=int, default=5000)

    p = sub.add_parser("synth", help="labeled synthetic examples")
    p.add_argument("--n", type=int, default=240)
    p.add_argument("--seed", type=int, default=20261213)
    p.add_argument("--out", required=True)

    p = sub.add_parser("measure", help="outcome metrics + sample-size needs")
    p.add_argument("--in", dest="inp", required=True)

    p = sub.add_parser("optimize", help="compile a candidate template")
    p.add_argument("--in", dest="inp", required=True)
    p.add_argument("--out", required=True, help="candidate artifact directory")
    p.add_argument("--optimizer", choices=["bootstrap", "mipro"], default="bootstrap")
    p.add_argument("--max-calls", type=int, default=DEFAULT_MAX_CALLS)
    p.add_argument("--max-usd", type=float, default=DEFAULT_MAX_USD)
    p.add_argument(
        "--allow-lm-calls",
        action="store_true",
        help="use a real LM from environment config (default: offline DummyLM)",
    )

    args = parser.parse_args(argv)

    if args.cmd == "export":
        examples = export_examples(args.db, limit=args.limit)
        write_jsonl(args.out, examples)
        print(f"exported {len(examples)} examples (metadata only) to {args.out}")
        print(metrics.measure(examples).render())
        return 0

    if args.cmd == "synth":
        examples = synthetic.generate(n=args.n, seed=args.seed)
        write_jsonl(args.out, examples)
        print(f"wrote {len(examples)} SYNTHETIC labeled examples to {args.out}")
        print(metrics.measure(examples).render())
        return 0

    if args.cmd == "measure":
        examples = load_jsonl(args.inp)
        report = metrics.measure(examples)
        print(report.render())
        if report.first_pass_rate is not None and 0 < report.first_pass_rate < 0.9:
            need = metrics.required_sample_size(report.first_pass_rate, 0.10)
            print(
                f"to detect a +10pp first-pass improvement from "
                f"{report.first_pass_rate:.2f} (alpha=0.05, power=0.80): "
                f"~{need} labeled assignments per arm"
            )
        return 0

    if args.cmd == "optimize":
        examples = load_jsonl(args.inp)
        report = metrics.measure(examples)
        budget = Budget(max_calls=args.max_calls, max_usd=args.max_usd)
        try:
            if args.allow_lm_calls:
                lm, model = _real_lm()
                lm_label = f"real LM via environment: {model}"
            else:
                lm, lm_label = dummy_lm(), "offline DummyLM (plumbing proof, no learning claim)"
            result = compile_candidate(
                examples, budget, lm=lm, optimizer=args.optimizer
            )
        except (BudgetExceeded, DSPyUnavailable, ValueError) as exc:
            print(f"optimize aborted: {exc}", file=sys.stderr)
            print(f"budget at abort: {budget.summary()}", file=sys.stderr)
            return 1
        manifest = {
            "provenance": "synthetic" if report.synthetic else "maestro-export",
            "synthetic": report.synthetic,
            "lm": lm_label,
            "optimizer": result["optimizer"],
            "n_examples": report.n_total,
            "n_labeled": report.n_labeled,
            "n_train_first_pass": result["n_train_first_pass"],
            "n_demos": result["n_demos"],
            "baseline_metrics": {
                "first_pass_rate": report.first_pass_rate,
                "mean_repair_rounds": report.mean_repair_rounds,
                "median_duration_seconds": report.median_duration_seconds,
                "classification_accuracy": report.classification_accuracy,
                "mean_score": report.mean_score,
            },
            "budget": budget.summary(),
        }
        written = write_candidate(args.out, result["template_text"], manifest)
        print(f"candidate written: {written['template_path']}")
        print(f"manifest: {written['manifest_path']}")
        print(f"status: {written['status']} — {written['return_path']}")
        print(f"budget: {budget.summary()}")
        return 0

    return 2


if __name__ == "__main__":
    raise SystemExit(main())
