"""Labeled synthetic examples for pipeline testing and initial measurement.

Used only while real maestro traces are too few to learn from. Every row
carries ``synthetic=True`` and ``source="synthetic"``; reports label the
provenance, and candidate manifests record it, so synthetic results can
never be mistaken for evidence about real assignments.

The generator encodes plausible structure (sensitive/large work repairs
more and takes longer; under-classification is occasionally raised) so
the pipeline, metric, and optimizer mechanics can be exercised end to
end. It proves the plumbing, not the learning.
"""

from __future__ import annotations

import hashlib
import random

from .schema import SENSITIVE_ACTIONS, Example


def generate(n: int = 240, seed: int = 20261213) -> list[Example]:
    if n <= 0:
        raise ValueError("n must be positive")
    rng = random.Random(seed)
    examples: list[Example] = []
    for i in range(n):
        sensitivity = rng.choices(
            ["normal", "large", "sensitive"], weights=[0.6, 0.25, 0.15]
        )[0]
        actions: list[str] = []
        if sensitivity == "sensitive":
            actions = rng.sample(SENSITIVE_ACTIONS, k=rng.choice([0, 1, 1, 2]))
        # Under-classification: a small share of normal/large tasks get
        # raised to sensitive mid-flight.
        raised = sensitivity != "sensitive" and rng.random() < 0.04
        if raised:
            sensitivity_final = "sensitive"
            actions = [rng.choice(SENSITIVE_ACTIONS)]
        else:
            sensitivity_final = sensitivity

        difficulty = {"normal": 0.0, "large": 0.18, "sensitive": 0.28}[sensitivity]
        first_pass = rng.random() > 0.28 + difficulty
        repair = 0 if first_pass else rng.choice([1, 1, 2, 3])
        base_hours = {"normal": 3, "large": 14, "sensitive": 22}[sensitivity]
        duration = base_hours * 3600 * rng.lognormvariate(0, 0.7) * (1 + 0.6 * repair)

        examples.append(
            Example(
                task_ref=hashlib.sha256(f"synthetic-{seed}-{i}".encode()).hexdigest()[:12],
                sensitivity=sensitivity_final,
                side_effect_class=rng.choices(
                    ["repeatable", "idempotent-keyed", "never-auto-retry"],
                    weights=[0.7, 0.2, 0.1],
                )[0],
                assignment_mode=rng.choices(["named", "available"], weights=[0.85, 0.15])[0],
                sensitive_actions=actions,
                has_deadline=rng.random() < 0.4,
                attempt=rng.choice([0, 0, 0, 1]),
                state="accepted" if repair < 3 else "escalated_owner",
                first_pass_accept=first_pass,
                repair_rounds=repair,
                duration_seconds=round(duration, 1),
                sensitivity_raised=raised,
                review_rounds=repair + 1,
                required_reviewers=1 if sensitivity_final == "normal" else 2,
                synthetic=True,
                source="synthetic",
            )
        )
    for ex in examples:
        ex.validate()
    return examples
