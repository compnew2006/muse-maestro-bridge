"""Sidecar tests. Run: python -m unittest discover -s sidecar/tests -v
(from repo root, with sidecar/ on PYTHONPATH — see sidecar/README.md).
DSPy tests skip cleanly when dspy is not installed.
"""

import hashlib
import os
import sqlite3
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

from dspy_learning import metrics, synthetic  # noqa: E402
from dspy_learning.budget import Budget, BudgetExceeded  # noqa: E402
from dspy_learning.candidate import write_candidate  # noqa: E402
from dspy_learning.export import connect_readonly, export_examples  # noqa: E402
from dspy_learning.schema import Example, load_jsonl, write_jsonl  # noqa: E402
from dspy_learning.template import Brief, rubric_score  # noqa: E402

NANOS = 1_000_000_000


def make_maestro_db(path):
    """Real-schema fixture: DDL verbatim from internal/store/store.go
    (synthetic.MAESTRO_DDL) and rows written the way the Go store
    writes them. In particular a unanimous review decision sets
    review_rounds.state and leaves decision='' — decision is set only
    for maestro tie-break / owner decisions. The previous fixture
    invented state='closed' + decision='accept', which masked the
    zero-labeled-examples export defect.
    """
    conn = sqlite3.connect(path)
    conn.executescript(synthetic.MAESTRO_DDL)
    base = 1_700_000_000 * NANOS

    def task(task_id, state, sensitivity="normal", mode="named",
              side_effect="repeatable", attempt=0, deadline=None,
              repair_rounds=0, actions="[]", updated_offset=7200):
        conn.execute(
            "INSERT INTO tasks (task_id, title, mode, sensitivity,"
            " side_effect_class, state, assignee, attempt, assign_payload,"
            " deadline, created_at, updated_at, repair_rounds,"
            " classification_reason, sensitive_actions)"
            " VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
            (task_id, f"CLIENT TITLE {task_id}", mode, sensitivity,
             side_effect, state, "member-a", attempt, b"RAW BRIEF",
             deadline, base, base + updated_offset * NANOS, repair_rounds,
             "because reasons", actions),
        )

    def round_(task_id, rnd, state, decision="", decided_by="",
               sensitivity="normal", required=1, closed_offset=7200):
        conn.execute(
            "INSERT INTO review_rounds (task_id, round, result_envelope_id,"
            " executor, sensitivity, required, state, decision, decided_by,"
            " created_at, closed_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)",
            (task_id, rnd, f"env-{task_id}-{rnd}", "member-a", sensitivity,
             required, state, decision, decided_by, base,
             None if closed_offset is None else base + closed_offset * NANOS),
        )

    # 1. Unanimous first-pass accept: state=accepted, decision=''.
    task("task-secret-1", "accepted")
    round_("task-secret-1", 1, "accepted")
    # 2. Repair then accept, sensitivity raised mid-flight.
    task("task-secret-2", "accepted", sensitivity="sensitive",
         side_effect="never-auto-retry", attempt=1,
         deadline=base + 86400 * NANOS, repair_rounds=1,
         actions='["money"]', updated_offset=90000)
    round_("task-secret-2", 1, "repair", closed_offset=40000)
    round_("task-secret-2", 2, "accepted", sensitivity="sensitive",
           required=2, closed_offset=90000)
    conn.execute(
        "INSERT INTO audit VALUES (?,?,?,?,?,?,?,?)",
        (1, base, "member-b", "task.sensitivity_raised", "task-secret-2",
         "free-text reason with client detail", b"", b""),
    )
    # 3. Unanimous reject.
    task("task-3", "rejected", updated_offset=5000)
    round_("task-3", 1, "rejected", closed_offset=5000)
    # 4. Split quorum, maestro tie-break accept: decision is set here.
    task("task-4", "accepted", sensitivity="large", updated_offset=8000)
    round_("task-4", 1, "accepted", decision="accept", decided_by="maestro",
           sensitivity="large", required=2, closed_offset=8000)
    # 5. Two repairs then a third repair verdict at the cap: escalated
    #    to the owner, round not closed, tasks.repair_rounds stays 2.
    task("task-5", "escalated_owner", repair_rounds=2, updated_offset=60000)
    round_("task-5", 1, "repair", closed_offset=20000)
    round_("task-5", 2, "repair", closed_offset=40000)
    round_("task-5", 3, "escalated_owner", closed_offset=None)
    # 6. Still in review: open round, no label yet.
    task("task-6", "awaiting_review")
    round_("task-6", 1, "open", closed_offset=None)
    # 7. Round superseded by a plan change, then accepted: the first
    #    completed review accepted.
    task("task-7", "accepted", attempt=1, updated_offset=10000)
    round_("task-7", 1, "superseded", closed_offset=3000)
    round_("task-7", 2, "accepted", closed_offset=10000)
    # 8. Cancelled before any verdict.
    task("task-8", "cancelled", updated_offset=4000)
    round_("task-8", 1, "cancelled", closed_offset=4000)
    # 9. Assigned, never reached review.
    task("task-9", "assigned")
    conn.commit()
    conn.close()


class ExportTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.db = os.path.join(self.tmp.name, "maestro.db")
        make_maestro_db(self.db)

    def tearDown(self):
        self.tmp.cleanup()

    def test_metadata_only_no_raw_records(self):
        examples = export_examples(self.db)
        self.assertEqual(len(examples), 9)
        blob = "\n".join(e.to_json() for e in examples)
        for forbidden in ("CLIENT TITLE", "RAW BRIEF", "member-a",
                          "task-secret", "env-task", "client detail",
                          "because reasons"):
            self.assertNotIn(forbidden, blob)

    def test_outcome_labels_from_real_round_states(self):
        examples = export_examples(self.db)
        labeled = [e for e in examples if e.labeled]
        # Regression: deriving labels from review_rounds.decision
        # ('' on unanimous decisions) labeled 0 of these.
        self.assertEqual(len(labeled), 6)
        first_pass = [e for e in labeled if e.first_pass_accept]
        self.assertEqual(len(first_pass), 3)  # tasks 1, 4 (tie-break), 7
        repaired = [e for e in labeled if e.sensitivity_raised]
        self.assertEqual(len(repaired), 1)
        self.assertFalse(repaired[0].first_pass_accept)
        self.assertEqual(repaired[0].repair_rounds, 1)
        self.assertFalse(repaired[0].classification_correct)
        self.assertEqual(repaired[0].sensitive_actions, ["money"])
        self.assertAlmostEqual(repaired[0].duration_seconds, 90000, delta=1)
        rejected = [e for e in labeled if e.state == "rejected"]
        self.assertEqual(len(rejected), 1)
        self.assertFalse(rejected[0].first_pass_accept)
        self.assertAlmostEqual(rejected[0].duration_seconds, 5000, delta=1)
        escalated = [e for e in labeled if e.state == "escalated_owner"]
        self.assertEqual(len(escalated), 1)
        self.assertFalse(escalated[0].first_pass_accept)
        self.assertEqual(escalated[0].repair_rounds, 2)
        self.assertIsNone(escalated[0].duration_seconds)  # still in flight
        unlabeled = [e for e in examples if not e.labeled]
        self.assertEqual(
            sorted(e.state for e in unlabeled),
            ["assigned", "awaiting_review", "cancelled"],
        )
        for e in unlabeled:
            self.assertIsNone(e.repair_rounds)
        cancelled = [e for e in unlabeled if e.state == "cancelled"][0]
        self.assertAlmostEqual(cancelled.duration_seconds, 4000, delta=1)

    def test_real_schema_synthetic_db_exports_labeled_examples(self):
        # Volume proof through the real export path: a synthetic DB
        # with the verbatim maestro schema and Go-shaped rows must
        # export non-zero (here: all) labeled examples.
        path = os.path.join(self.tmp.name, "synthetic-maestro.db")
        synthetic.make_synthetic_maestro_db(path, n=240)
        examples = export_examples(path)
        report = metrics.measure(examples)
        self.assertEqual(report.n_total, 240)
        self.assertEqual(report.n_labeled, 240)
        self.assertTrue(0 < report.first_pass_rate < 1)
        self.assertTrue(0 <= report.mean_score <= 1)
        blob = "\n".join(e.to_json() for e in examples)
        for forbidden in ("SYNTHETIC TITLE", "SYNTHETIC BRIEF",
                          "member-executor", "member-reviewer",
                          "synthetic-task", "env-20261213"):
            self.assertNotIn(forbidden, blob)

    def test_readonly_db_unchanged_and_writes_refused(self):
        before = hashlib.sha256(open(self.db, "rb").read()).hexdigest()  # noqa
        export_examples(self.db)
        after = hashlib.sha256(open(self.db, "rb").read()).hexdigest()
        self.assertEqual(before, after)
        conn = connect_readonly(self.db)
        with self.assertRaises(sqlite3.OperationalError):
            conn.execute("UPDATE tasks SET state='x'")
        conn.close()


class SchemaTest(unittest.TestCase):
    def test_forbidden_field_rejected(self):
        with self.assertRaises(ValueError):
            Example.from_json(
                '{"task_ref":"x","sensitivity":"normal",'
                '"side_effect_class":"repeatable","assignment_mode":"named",'
                '"title":"raw"}'
            )

    def test_synthetic_label_enforced(self):
        with self.assertRaises(ValueError):
            Example(task_ref="x", sensitivity="normal",
                    side_effect_class="repeatable", assignment_mode="named",
                    synthetic=True, source="maestro-export").validate()


class SyntheticAndMetricsTest(unittest.TestCase):
    def test_synthetic_labeled_and_deterministic(self):
        a, b = synthetic.generate(50), synthetic.generate(50)
        self.assertTrue(all(e.synthetic and e.source == "synthetic" for e in a))
        self.assertEqual([e.to_json() for e in a], [e.to_json() for e in b])

    def test_measure_and_score_bounds(self):
        report = metrics.measure(synthetic.generate(240))
        self.assertTrue(report.synthetic)
        self.assertEqual(report.n_labeled, 240)
        self.assertTrue(0 < report.first_pass_rate < 1)
        self.assertTrue(0 <= report.mean_score <= 1)
        self.assertIn("SYNTHETIC", report.render())

    def test_sample_size(self):
        # Detecting 0.70 -> 0.80 at alpha .05 / power .80 needs ~291/arm.
        n = metrics.required_sample_size(0.70, 0.10)
        self.assertTrue(280 <= n <= 305, n)
        self.assertGreater(metrics.required_sample_size(0.70, 0.05), n)

    def test_jsonl_roundtrip(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "ex.jsonl")
            write_jsonl(path, synthetic.generate(10))
            self.assertEqual(len(load_jsonl(path)), 10)


class BudgetTest(unittest.TestCase):
    def test_call_cap_enforced_before_call(self):
        budget = Budget(max_calls=2, max_usd=100)
        budget.charge("a")
        budget.charge("b")
        with self.assertRaises(BudgetExceeded):
            budget.charge("c")
        self.assertEqual(budget.calls, 2)

    def test_cost_cap_enforced(self):
        budget = Budget(max_calls=100, max_usd=0.05, est_usd_per_call=0.02)
        budget.charge("a")
        budget.charge("b")
        with self.assertRaises(BudgetExceeded):
            budget.charge("c")


class TemplateTest(unittest.TestCase):
    def test_rubric_rewards_complete_brief(self):
        good = Brief(
            goal="Outcome that counts as done.",
            scope_of_work="In scope: only this. Out of scope: the rest; stop if larger.",
            deliverable="Report with evidence files the reviewer can verify.",
            classification_reason="normal; approved sensitive-action list checked.",
        )
        self.assertEqual(rubric_score(good, "normal"), 1.0)
        self.assertEqual(rubric_score(Brief(), "normal"), 0.0)


class CandidateTest(unittest.TestCase):
    def test_write_candidate_manifest(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = os.path.join(tmp, "candidate-1")
            written = write_candidate(out, "template body\n", {"synthetic": True})
            self.assertEqual(written["status"], "candidate-awaiting-review")
            self.assertTrue(os.path.exists(written["manifest_path"]))
            self.assertEqual(
                written["template_sha256"],
                hashlib.sha256(b"template body\n").hexdigest(),
            )

    def test_refuses_skill_and_prompts_trees(self):
        for tree in ("skill", "prompts"):
            with self.assertRaises(ValueError):
                write_candidate(f"/tmp/x/{tree}/candidate", "t", {})


try:
    import dspy  # noqa: F401
    HAS_DSPY = True
except ImportError:
    HAS_DSPY = False


@unittest.skipUnless(HAS_DSPY, "dspy not installed")
class ProgramTest(unittest.TestCase):
    def test_compile_offline_dummy_and_budget_charged(self):
        from dspy_learning.program import compile_candidate, dummy_lm

        budget = Budget(max_calls=50, max_usd=5.0)
        result = compile_candidate(synthetic.generate(60), budget, lm=dummy_lm())
        self.assertGreater(result["n_train_first_pass"], 4)
        self.assertGreaterEqual(result["n_demos"], 1)
        self.assertIn("scope_of_work", result["template_text"])
        self.assertGreater(budget.calls, 0)  # callback charged every LM call

    def test_budget_cap_aborts_compile(self):
        from dspy_learning.program import compile_candidate, dummy_lm

        budget = Budget(max_calls=1, max_usd=5.0)
        with self.assertRaises(BudgetExceeded):
            compile_candidate(synthetic.generate(60), budget, lm=dummy_lm())


if __name__ == "__main__":
    unittest.main()
