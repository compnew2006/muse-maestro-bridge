"""Read-only export of assignment traces from the maestro database.

The sidecar runs only on the maestro account, offline, in batches. It
opens the maestro SQLite database with ``mode=ro`` plus
``PRAGMA query_only`` and selects an explicit allowlist of metadata
columns from ``tasks``, ``review_rounds`` and ``audit`` (kind/subject
only, for sensitivity-raise detection).

It never reads: task titles, assign payloads, classification reasons,
member names, envelope IDs, audit details, queue payloads, or any other
raw client record. Task IDs leave only as truncated SHA-256 refs.

Outcome labels come from ``review_rounds.state``, the column the Go
store actually writes on every decided round (internal/store/reviews.go:
accepted / repair / rejected / escalated_owner, plus open / tie_break /
cancelled / superseded while undecided). The ``decision`` column is NOT
the outcome: it stays '' for a unanimous-quorum decision and is set only
for a maestro tie-break, an owner decision, or a sensitivity-lowering
re-decision. Deriving first-pass acceptance from ``decision`` therefore
labels ~nothing in a real database (the defect this module once had:
export from a real-shaped DB produced zero labeled examples).
"""

from __future__ import annotations

import hashlib
import json
import sqlite3

from .schema import TERMINAL_STATES, Example

_NANOS = 1_000_000_000

# review_rounds.state values that record a reached verdict
# (internal/store/reviews.go Review* constants, plus the
# cancelled/superseded closings in internal/store/owner.go).
# escalated_owner means a repair verdict hit the repair cap: decided,
# and not an accept. open/tie_break are still undecided;
# cancelled/superseded rounds were closed before any verdict.
_DECIDED_ROUND_STATES = ("accepted", "repair", "rejected", "escalated_owner")


def _task_ref(task_id: str) -> str:
    return hashlib.sha256(task_id.encode()).hexdigest()[:12]


def connect_readonly(db_path: str) -> sqlite3.Connection:
    """Open the maestro DB strictly read-only; writes fail at SQLite."""
    uri = f"file:{db_path}?mode=ro"
    conn = sqlite3.connect(uri, uri=True)
    conn.execute("PRAGMA query_only = ON")
    conn.row_factory = sqlite3.Row
    return conn


def export_examples(db_path: str, limit: int = 5000) -> list[Example]:
    """Export up to ``limit`` most recent tasks as labeled examples."""
    if limit <= 0:
        raise ValueError("limit must be positive")
    conn = connect_readonly(db_path)
    try:
        return _export(conn, limit)
    finally:
        conn.close()


def _first_pass_accept(rounds: list[sqlite3.Row]) -> bool | None:
    """First-pass label from the first round that reached a verdict.

    Undecided rounds (open, tie_break) and rounds closed without a
    verdict (cancelled, superseded by a plan change) are skipped: the
    label is whether the first completed review accepted. None while
    no round has decided.
    """
    for r in rounds:
        if r["state"] in _DECIDED_ROUND_STATES:
            return r["state"] == "accepted"
        # Defensive fallback for a row whose state is unrecognized but
        # carries an explicit tie-break/owner decision verdict.
        if r["state"] not in ("open", "tie_break", "cancelled", "superseded"):
            if r["decision"] == "accept":
                return True
            if r["decision"] in ("repair", "reject"):
                return False
    return None


def _duration_seconds(task: sqlite3.Row, rounds: list[sqlite3.Row]) -> float | None:
    """Created -> final outcome, or None while the task is in flight.

    A decided accept/reject round's closed_at is the outcome time;
    other terminal states (cancelled, outcome_resolved) use the task's
    updated_at. An in-flight task (e.g. mid-repair) has no duration
    yet — reporting time-to-last-round would flatter it in the metric.
    """
    final = [
        r["closed_at"]
        for r in rounds
        if r["state"] in ("accepted", "rejected") and r["closed_at"]
    ]
    if final:
        return (max(final) - task["created_at"]) / _NANOS
    if task["state"] in TERMINAL_STATES:
        return (task["updated_at"] - task["created_at"]) / _NANOS
    return None


def _export(conn: sqlite3.Connection, limit: int) -> list[Example]:
    tasks = conn.execute(
        """
        SELECT task_id, mode, sensitivity, side_effect_class, state,
               attempt, deadline, created_at, updated_at,
               repair_rounds, sensitive_actions
        FROM tasks ORDER BY created_at DESC LIMIT ?
        """,
        (limit,),
    ).fetchall()

    examples: list[Example] = []
    for t in tasks:
        task_id = t["task_id"]
        rounds = conn.execute(
            """
            SELECT round, sensitivity, required, state, decision,
                   created_at, closed_at
            FROM review_rounds WHERE task_id = ? ORDER BY round
            """,
            (task_id,),
        ).fetchall()
        raised = conn.execute(
            """
            SELECT COUNT(*) AS n FROM audit
            WHERE kind = 'task.sensitivity_raised' AND subject = ?
            """,
            (task_id,),
        ).fetchone()["n"]

        first_pass = _first_pass_accept(rounds)
        # Quorum of the first decided round (the labeled review);
        # fall back to the earliest round while undecided.
        required = None
        for r in rounds:
            if r["state"] in _DECIDED_ROUND_STATES:
                required = r["required"]
                break
        if required is None and rounds:
            required = rounds[0]["required"]

        try:
            actions = json.loads(t["sensitive_actions"] or "[]")
        except json.JSONDecodeError:
            actions = []
        if not isinstance(actions, list):
            actions = []

        ex = Example(
            task_ref=_task_ref(task_id),
            sensitivity=t["sensitivity"],
            side_effect_class=t["side_effect_class"],
            assignment_mode=t["mode"],
            sensitive_actions=[a for a in actions if isinstance(a, str)],
            has_deadline=t["deadline"] is not None,
            attempt=t["attempt"] or 0,
            state=t["state"],
            first_pass_accept=first_pass,
            # Repair count is a label only once a review has decided;
            # before that tasks.repair_rounds is just its 0 default.
            repair_rounds=t["repair_rounds"] if first_pass is not None else None,
            duration_seconds=_duration_seconds(t, rounds),
            sensitivity_raised=bool(raised),
            review_rounds=len(rounds),
            required_reviewers=required,
            synthetic=False,
            source="maestro-export",
        )
        ex.validate()
        examples.append(ex)
    return examples
