"""The one assignment template under optimization, and its rubric.

Scope of the experiment is deliberately one template first: the brief
the maestro composes for ``task.assign`` (goal / scope_of_work /
deliverable / classification_reason, per internal/task/task.go Assign).
Everything else — review requests, memory answers, install prompts —
is out of scope until this one proves value on real traces.

Offline, a generated brief cannot be executed, so compile-time scoring
uses a structural rubric (below) as a proxy, with demonstrations drawn
only from assignments that were accepted first-pass. The true outcome
metric (metrics.py) is what a candidate is judged on after deployment,
in shadow/A-B on real tasks. The rubric never substitutes for that.
"""

from __future__ import annotations

import re
from dataclasses import dataclass

# Byte caps mirror internal/task/task.go so a candidate brief that the
# bridge would refuse can never score well here.
CAPS = {"goal": 4000, "scope_of_work": 4000, "deliverable": 2000,
        "classification_reason": 1000}

BASELINE_TEMPLATE = """\
Compose one task.assign brief from the task features.

goal: one paragraph stating what outcome counts as done and why it matters.
scope_of_work: explicit bounds — what is in scope, what is out of scope,
  and the stop condition if the work turns out larger than the brief.
deliverable: the concrete artifact or report expected, and how the
  reviewer can verify it without trusting the executor's word
  (evidence, files, or a checkable result).
classification_reason: why this sensitivity classification, naming any
  listed sensitive actions; if none, say the approved list was checked.

Rules: no invented facts about the task; bounds before detail; every
deliverable verifiable; classification reason always present.
"""

_BOUNDS_MARKERS = ("out of scope", "in scope", "stop", "bound", "only", "not ")
_EVIDENCE_MARKERS = ("evidence", "verif", "check", "file", "report", "test", "proof")


@dataclass
class Brief:
    goal: str = ""
    scope_of_work: str = ""
    deliverable: str = ""
    classification_reason: str = ""

    def render(self) -> str:
        return (
            f"goal: {self.goal}\n"
            f"scope_of_work: {self.scope_of_work}\n"
            f"deliverable: {self.deliverable}\n"
            f"classification_reason: {self.classification_reason}\n"
        )


def rubric_score(brief: Brief, sensitivity: str) -> float:
    """Structural quality proxy in [0, 1]. See module docstring for limits."""
    score = 0.0
    fields = {
        "goal": brief.goal,
        "scope_of_work": brief.scope_of_work,
        "deliverable": brief.deliverable,
        "classification_reason": brief.classification_reason,
    }
    # Presence within bridge caps: 0.4 total.
    for name, text in fields.items():
        if text.strip() and len(text.encode()) <= CAPS[name]:
            score += 0.10
    scope = brief.scope_of_work.lower()
    if any(m in scope for m in _BOUNDS_MARKERS):
        score += 0.20  # explicit bounds / stop condition
    deliverable = brief.deliverable.lower()
    if any(m in deliverable for m in _EVIDENCE_MARKERS):
        score += 0.20  # reviewer-verifiable deliverable
    reason = brief.classification_reason.lower()
    if sensitivity.lower() in reason or "sensitive" in reason or "checked" in reason:
        score += 0.20  # classification actually justified
    return round(min(score, 1.0), 4)


def render_candidate_template(instruction: str, demos: list[dict]) -> str:
    """Render a compiled program back into a reviewable template text.

    The candidate is a document a human reviews and, if approved, ships
    through the signed-update path — never a silent in-place edit.
    """
    parts = [instruction.strip(), ""]
    if demos:
        parts.append("Worked examples (from first-pass-accepted assignments):")
        for i, demo in enumerate(demos, 1):
            parts.append(f"\nExample {i} features: {demo.get('task_features', '')}")
            for name in ("goal", "scope_of_work", "deliverable", "classification_reason"):
                if demo.get(name):
                    parts.append(f"{name}: {demo[name]}")
    return "\n".join(parts).strip() + "\n"


_WHITESPACE = re.compile(r"\s+")


def normalize(text: str) -> str:
    return _WHITESPACE.sub(" ", text).strip()
