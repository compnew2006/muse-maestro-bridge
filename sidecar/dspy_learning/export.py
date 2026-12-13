"""Read-only export of assignment traces from the maestro database.

The sidecar runs only on the maestro account, offline, in batches. It
opens the maestro SQLite database with ``mode=ro`` plus
``PRAGMA query_only`` and selects an explicit allowlist of metadata
columns from ``tasks``, ``review_rounds``, ``review_assignments`` and
``audit`` (kind/subject only, for sensitivity-raise detection).

It never reads: task titles, assign payloads, classification reasons,
member names, envelope IDs, audit details, queue payloads, or any other
raw client record. Task IDs leave only as truncated SHA-256 refs.
"""

from __future__ import annotations

import hashlib
import json
import sqlite3

from .schema import Example

_NANOS = 1_000_000_000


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
            SELECT round, sensitivity, required, decision,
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

        first_pass: bool | None = None
        required: int | None = None
        duration: float | None = None
        if rounds:
            first = rounds[0]
            required = first["required"]
            if first["decision"]:
                first_pass = first["decision"] == "accept"
            closed = [r["closed_at"] for r in rounds if r["closed_at"]]
            if closed:
                duration = (max(closed) - t["created_at"]) / _NANOS
        if duration is None and t["state"] in (
            "accepted",
            "rejected",
            "cancelled",
            "outcome_resolved",
        ):
            duration = (t["updated_at"] - t["created_at"]) / _NANOS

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
            repair_rounds=t["repair_rounds"] if rounds else None,
            duration_seconds=duration,
            sensitivity_raised=bool(raised),
            review_rounds=len(rounds),
            required_reviewers=required,
            synthetic=False,
            source="maestro-export",
        )
        ex.validate()
        examples.append(ex)
    return examples
