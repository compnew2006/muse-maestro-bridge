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


# --- Real-schema synthetic maestro DB -------------------------------------
# Table DDL copied verbatim from internal/store/store.go migrate() for
# the tables the export path touches or must provably ignore. Rows are
# written the way the Go store writes them — in particular a unanimous
# review decision sets review_rounds.state (accepted/repair/rejected)
# and leaves decision='' (decision is tie-break/owner only). This is
# the fixture that proves export from a real-shaped database yields
# labeled examples; the earlier hand-invented fixture (state='closed',
# decision='accept') masked a zero-labeled-examples defect.

MAESTRO_DDL = """
CREATE TABLE tasks (
    task_id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    mode TEXT NOT NULL,
    sensitivity TEXT NOT NULL,
    side_effect_class TEXT NOT NULL,
    state TEXT NOT NULL,
    assignee TEXT NOT NULL DEFAULT '',
    candidates TEXT NOT NULL DEFAULT '[]',
    excluded TEXT NOT NULL DEFAULT '[]',
    past_assignees TEXT NOT NULL DEFAULT '[]',
    attempt INTEGER NOT NULL DEFAULT 0,
    assign_payload BLOB NOT NULL,
    deadline INTEGER,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    assigned_at INTEGER,
    accepted_at INTEGER,
    last_progress_at INTEGER,
    stuck_at INTEGER,
    stuck_reason TEXT NOT NULL DEFAULT '',
    stuck_from TEXT NOT NULL DEFAULT '',
    result_envelope_id TEXT NOT NULL DEFAULT '',
    accepted_result_envelope_id TEXT NOT NULL DEFAULT '',
    outcome_resolution TEXT NOT NULL DEFAULT '',
    repair_rounds INTEGER NOT NULL DEFAULT 0,
    classification_reason TEXT NOT NULL DEFAULT '',
    sensitive_actions TEXT NOT NULL DEFAULT '[]',
    owner_approval_state TEXT NOT NULL DEFAULT 'not_required',
    owner_approval_id TEXT NOT NULL DEFAULT '',
    paused_from TEXT NOT NULL DEFAULT '',
    pause_source TEXT NOT NULL DEFAULT '',
    pause_reason TEXT NOT NULL DEFAULT '',
    narrowed_scope TEXT NOT NULL DEFAULT '',
    plan_revision INTEGER NOT NULL DEFAULT 1);
CREATE TABLE task_results (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id TEXT NOT NULL,
    envelope_id TEXT NOT NULL UNIQUE,
    from_member TEXT NOT NULL,
    disposition TEXT NOT NULL,
    at INTEGER NOT NULL);
CREATE TABLE review_rounds (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id TEXT NOT NULL,
    round INTEGER NOT NULL,
    result_envelope_id TEXT NOT NULL,
    executor TEXT NOT NULL,
    sensitivity TEXT NOT NULL,
    required INTEGER NOT NULL,
    state TEXT NOT NULL,
    decision TEXT NOT NULL DEFAULT '',
    decided_by TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    closed_at INTEGER,
    UNIQUE (task_id, round));
CREATE TABLE review_assignments (
    round_id INTEGER NOT NULL,
    reviewer TEXT NOT NULL,
    requested_at INTEGER NOT NULL,
    verdict TEXT NOT NULL DEFAULT '',
    verdict_envelope_id TEXT NOT NULL DEFAULT '',
    verdict_at INTEGER,
    PRIMARY KEY (round_id, reviewer));
CREATE TABLE audit (
    seq INTEGER PRIMARY KEY,
    at INTEGER NOT NULL,
    actor TEXT NOT NULL,
    kind TEXT NOT NULL,
    subject TEXT NOT NULL,
    detail TEXT NOT NULL,
    prev_hash BLOB NOT NULL,
    hash BLOB NOT NULL);
CREATE TABLE traces (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    at INTEGER NOT NULL,
    kind TEXT NOT NULL,
    from_member TEXT NOT NULL,
    to_member TEXT NOT NULL DEFAULT '',
    envelope_id TEXT NOT NULL,
    task_id TEXT NOT NULL DEFAULT '',
    scope TEXT NOT NULL DEFAULT '',
    ref_envelope_id TEXT NOT NULL DEFAULT '');
"""

_NANOS = 1_000_000_000
_REQUIRED = {"normal": 1, "large": 2, "sensitive": 2}


def make_synthetic_maestro_db(path: str, n: int = 240, seed: int = 20261213) -> None:
    """Write a synthetic maestro DB with the real schema and the row
    shapes the Go store produces, for export-path measurement.

    Same outcome distribution as generate(); every task reaches a
    decided review round (accepted, or escalated_owner at the repair
    cap), so a correct export labels all n examples. The data is
    synthetic — exports from it must be reported as a plumbing proof,
    never as real traces (export itself cannot know the difference).
    """
    import json
    import sqlite3

    if n <= 0:
        raise ValueError("n must be positive")
    rng = random.Random(seed)
    conn = sqlite3.connect(path)
    try:
        conn.executescript(MAESTRO_DDL)
        base = 1_700_000_000 * _NANOS
        audit_seq = 0
        for i in range(n):
            sensitivity = rng.choices(
                ["normal", "large", "sensitive"], weights=[0.6, 0.25, 0.15]
            )[0]
            actions: list[str] = []
            if sensitivity == "sensitive":
                actions = rng.sample(SENSITIVE_ACTIONS, k=rng.choice([0, 1, 1, 2]))
            raised = sensitivity != "sensitive" and rng.random() < 0.04
            final_sensitivity = "sensitive" if raised else sensitivity
            if raised:
                actions = [rng.choice(SENSITIVE_ACTIONS)]

            difficulty = {"normal": 0.0, "large": 0.18, "sensitive": 0.28}[sensitivity]
            first_pass = rng.random() > 0.28 + difficulty
            repair_verdicts = 0 if first_pass else rng.choice([1, 1, 2, 3])
            base_hours = {"normal": 3, "large": 14, "sensitive": 22}[sensitivity]
            duration_s = (
                base_hours * 3600 * rng.lognormvariate(0, 0.7)
                * (1 + 0.6 * repair_verdicts)
            )
            # Repair cap (MaxRepairRounds=2): a third repair verdict
            # escalates to the owner and does not increment
            # tasks.repair_rounds; the round stays open-ended
            # (closed_at NULL) until the owner decides.
            escalated = repair_verdicts > 2
            task_repair_rounds = min(repair_verdicts, 2)
            task_state = "escalated_owner" if escalated else "accepted"
            created = base + i * 3600 * _NANOS
            closed = created + int(duration_s * _NANOS)
            task_id = f"synthetic-task-{seed}-{i}"
            mode = rng.choices(["named", "available"], weights=[0.85, 0.15])[0]
            side_effect = rng.choices(
                ["repeatable", "idempotent-keyed", "never-auto-retry"],
                weights=[0.7, 0.2, 0.1],
            )[0]
            attempt = rng.choice([0, 0, 0, 1])
            deadline = created + 86400 * _NANOS if rng.random() < 0.4 else None
            n_rounds = repair_verdicts + (0 if escalated else 1)
            last_env = f"env-{seed}-{i}-{n_rounds}"
            conn.execute(
                "INSERT INTO tasks (task_id, title, mode, sensitivity,"
                " side_effect_class, state, assignee, attempt, assign_payload,"
                " deadline, created_at, updated_at, assigned_at,"
                " result_envelope_id, accepted_result_envelope_id,"
                " repair_rounds, classification_reason, sensitive_actions)"
                " VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
                (
                    task_id, f"SYNTHETIC TITLE {i}", mode, final_sensitivity,
                    side_effect, task_state, "member-executor", attempt,
                    b"SYNTHETIC BRIEF", deadline, created, closed, created,
                    last_env, "" if escalated else last_env,
                    task_repair_rounds, "synthetic reason", json.dumps(actions),
                ),
            )
            if raised:
                audit_seq += 1
                conn.execute(
                    "INSERT INTO audit VALUES (?,?,?,?,?,?,?,?)",
                    (audit_seq, created, "member-executor",
                     "task.sensitivity_raised", task_id,
                     '{"reason":"synthetic"}', b"", b""),
                )
            # Rounds: repair verdicts first, then accept (or the
            # escalating repair verdict). Unanimous quorum throughout,
            # so decision/decided_by stay '' exactly as the Go store
            # writes them; verdicts live in review_assignments.
            span = (closed - created) // max(n_rounds, 1)
            for rnd in range(1, n_rounds + 1):
                is_last = rnd == n_rounds
                if escalated and is_last:
                    round_state, verdict = "escalated_owner", "repair"
                elif is_last:
                    round_state, verdict = "accepted", "accept"
                else:
                    round_state, verdict = "repair", "repair"
                round_created = created + span * (rnd - 1)
                round_closed = None if round_state == "escalated_owner" else (
                    closed if is_last else created + span * rnd
                )
                env = f"env-{seed}-{i}-{rnd}"
                cur = conn.execute(
                    "INSERT INTO review_rounds (task_id, round,"
                    " result_envelope_id, executor, sensitivity, required,"
                    " state, decision, decided_by, created_at, closed_at)"
                    " VALUES (?,?,?,?,?,?,?,?,?,?,?)",
                    (task_id, rnd, env, "member-executor", final_sensitivity,
                     _REQUIRED[final_sensitivity], round_state, "", "",
                     round_created, round_closed),
                )
                disposition = {
                    "accepted": "accepted",
                    "repair": "repair_requested",
                    "escalated_owner": "pending_review",
                }[round_state]
                conn.execute(
                    "INSERT INTO task_results (task_id, envelope_id,"
                    " from_member, disposition, at) VALUES (?,?,?,?,?)",
                    (task_id, env, "member-executor", disposition, round_created),
                )
                for seat in range(_REQUIRED[final_sensitivity]):
                    conn.execute(
                        "INSERT INTO review_assignments (round_id, reviewer,"
                        " requested_at, verdict, verdict_envelope_id, verdict_at)"
                        " VALUES (?,?,?,?,?,?)",
                        (cur.lastrowid, f"member-reviewer-{seat}",
                         round_created, verdict, f"verdict-{env}-{seat}",
                         round_closed or closed),
                    )
            conn.execute(
                "INSERT INTO traces (at, kind, from_member, to_member,"
                " envelope_id, task_id) VALUES (?,?,?,?,?,?)",
                (created, "handoff", "maestro", "member-executor",
                 f"assign-{seed}-{i}", task_id),
            )
        conn.commit()
    finally:
        conn.close()
