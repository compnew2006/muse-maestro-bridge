"""Example schema for the DSPy learning sidecar.

One example = one finished (or in-flight) task assignment, reduced to
categorical features and outcome labels. Raw client records never enter
this schema: no titles, no brief text, no member names, no envelope IDs,
no free-text reasons. That is a hard boundary, enforced by the export
allowlist in export.py and re-checked here.
"""

from __future__ import annotations

import json
from dataclasses import asdict, dataclass, field

SENSITIVITIES = ("normal", "large", "sensitive")
SIDE_EFFECT_CLASSES = ("repeatable", "idempotent-keyed", "never-auto-retry")
ASSIGNMENT_MODES = ("named", "available")
# Approved sensitive-action categories (internal/task/owner.go). Categories
# only; the underlying work description never leaves the maestro DB.
SENSITIVE_ACTIONS = (
    "money",
    "secrets_permissions",
    "irreversible_delete_overwrite",
    "external_send_publish",
    "production_settings_deploy",
    "disclosure_legal_commitment",
    "never_auto_retry_unresolved",
)
TERMINAL_STATES = ("accepted", "rejected", "cancelled", "outcome_resolved")

# Fields that must never appear in an exported example.
FORBIDDEN_FIELDS = frozenset(
    {
        "title",
        "goal",
        "scope_of_work",
        "deliverable",
        "classification_reason",
        "assign_payload",
        "assignee",
        "member",
        "reviewer",
        "executor",
        "envelope_id",
        "detail",
        "stuck_reason",
    }
)


@dataclass
class Example:
    """One assignment reduced to features + outcome labels."""

    task_ref: str  # sha256(task_id)[:12]; never the raw task ID
    sensitivity: str  # final recorded classification
    side_effect_class: str
    assignment_mode: str
    sensitive_actions: list[str] = field(default_factory=list)
    has_deadline: bool = False
    attempt: int = 0
    state: str = ""
    # Outcome labels (None while the task has not reached review).
    first_pass_accept: bool | None = None
    repair_rounds: int | None = None
    duration_seconds: float | None = None
    sensitivity_raised: bool = False  # someone had to raise it later
    review_rounds: int = 0
    required_reviewers: int | None = None
    # Provenance. Synthetic rows are always labeled, never passed off
    # as real traces.
    synthetic: bool = False
    source: str = "maestro-export"

    def validate(self) -> None:
        if self.sensitivity not in SENSITIVITIES:
            raise ValueError(f"bad sensitivity {self.sensitivity!r}")
        if self.side_effect_class not in SIDE_EFFECT_CLASSES:
            raise ValueError(f"bad side_effect_class {self.side_effect_class!r}")
        if self.assignment_mode not in ASSIGNMENT_MODES:
            raise ValueError(f"bad assignment_mode {self.assignment_mode!r}")
        bad = [a for a in self.sensitive_actions if a not in SENSITIVE_ACTIONS]
        if bad:
            raise ValueError(f"unknown sensitive actions {bad!r}")
        if self.synthetic and self.source != "synthetic":
            raise ValueError("synthetic example must carry source='synthetic'")
        if not self.synthetic and self.source == "synthetic":
            raise ValueError("source='synthetic' must set synthetic=True")

    @property
    def classification_correct(self) -> bool:
        """The assignment-time classification needed no later raise.

        Over-classification (sensitive when it need not have been) is not
        observable from maestro metadata, so this measures only the
        dangerous direction: under-classification corrected later.
        """
        return not self.sensitivity_raised

    @property
    def labeled(self) -> bool:
        """Has a review outcome to learn from."""
        return self.first_pass_accept is not None

    def feature_text(self) -> str:
        """Categorical features as the DSPy program's input string."""
        actions = ",".join(self.sensitive_actions) or "none"
        return (
            f"sensitivity={self.sensitivity}; "
            f"side_effect_class={self.side_effect_class}; "
            f"assignment_mode={self.assignment_mode}; "
            f"sensitive_actions={actions}; "
            f"has_deadline={'yes' if self.has_deadline else 'no'}; "
            f"attempt={self.attempt}"
        )

    def to_json(self) -> str:
        self.validate()
        return json.dumps(asdict(self), sort_keys=True)

    @classmethod
    def from_json(cls, line: str) -> "Example":
        raw = json.loads(line)
        forbidden = FORBIDDEN_FIELDS & raw.keys()
        if forbidden:
            raise ValueError(f"example carries forbidden fields {sorted(forbidden)}")
        ex = cls(**raw)
        ex.validate()
        return ex


def load_jsonl(path: str) -> list[Example]:
    examples: list[Example] = []
    with open(path, encoding="utf-8") as fh:
        for lineno, line in enumerate(fh, 1):
            line = line.strip()
            if not line:
                continue
            try:
                examples.append(Example.from_json(line))
            except (ValueError, TypeError) as exc:
                raise ValueError(f"{path}:{lineno}: {exc}") from exc
    return examples


def write_jsonl(path: str, examples: list[Example]) -> None:
    with open(path, "w", encoding="utf-8") as fh:
        for ex in examples:
            fh.write(ex.to_json() + "\n")
