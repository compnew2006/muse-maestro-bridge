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
    conn = sqlite3.connect(path)
    conn.executescript(
        """
        CREATE TABLE tasks (
            task_id TEXT PRIMARY KEY, title TEXT, mode TEXT,
            sensitivity TEXT, side_effect_class TEXT, state TEXT,
            assignee TEXT, attempt INTEGER, assign_payload BLOB,
            deadline INTEGER, created_at INTEGER, updated_at INTEGER,
            repair_rounds INTEGER, classification_reason TEXT,
            sensitive_actions TEXT);
        CREATE TABLE review_rounds (
            id INTEGER PRIMARY KEY, task_id TEXT, round INTEGER,
            result_envelope_id TEXT, executor TEXT, sensitivity TEXT,
            required INTEGER, state TEXT, decision TEXT, decided_by TEXT,
            created_at INTEGER, closed_at INTEGER);
        CREATE TABLE audit (
            seq INTEGER PRIMARY KEY, at INTEGER, actor TEXT, kind TEXT,
            subject TEXT, detail TEXT, prev_hash BLOB, hash BLOB);
        """
    )
    base = 1_700_000_000 * NANOS
    conn.execute(
        "INSERT INTO tasks VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
        ("task-secret-1", "CLIENT TITLE", "named", "normal", "repeatable",
         "accepted", "member-a", 0, b"RAW BRIEF", None, base,
         base + 7200 * NANOS, 0, "because reasons", "[]"),
    )
    conn.execute(
        "INSERT INTO review_rounds VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
        (1, "task-secret-1", 1, "env-1", "member-a", "normal", 1,
         "closed", "accept", "", base, base + 7200 * NANOS),
    )
    conn.execute(
        "INSERT INTO tasks VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
        ("task-secret-2", "OTHER TITLE", "named", "sensitive",
         "never-auto-retry", "accepted", "member-b", 1, b"RAW2",
         base + 86400 * NANOS, base, base + 90000 * NANOS, 1,
         "money involved", '["money"]'),
    )
    conn.execute(
        "INSERT INTO review_rounds VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
        (2, "task-secret-2", 1, "env-2", "member-b", "normal", 1,
         "closed", "repair", "", base, base + 40000 * NANOS),
    )
    conn.execute(
        "INSERT INTO review_rounds VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
        (3, "task-secret-2", 2, "env-3", "member-b", "sensitive", 2,
         "closed", "accept", "", base, base + 90000 * NANOS),
    )
    conn.execute(
        "INSERT INTO audit VALUES (?,?,?,?,?,?,?,?)",
        (1, base, "member-b", "task.sensitivity_raised", "task-secret-2",
         "free-text reason with client detail", b"", b""),
    )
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
        self.assertEqual(len(examples), 2)
        blob = "\n".join(e.to_json() for e in examples)
        for forbidden in ("CLIENT TITLE", "RAW BRIEF", "member-a",
                          "task-secret", "env-1", "client detail",
                          "because reasons"):
            self.assertNotIn(forbidden, blob)

    def test_outcome_labels(self):
        by_ref = {e.task_ref: e for e in export_examples(self.db)}
        first = [e for e in by_ref.values() if e.first_pass_accept][0]
        self.assertEqual(first.repair_rounds, 0)
        self.assertTrue(first.classification_correct)
        repaired = [e for e in by_ref.values() if not e.first_pass_accept][0]
        self.assertEqual(repaired.repair_rounds, 1)
        self.assertTrue(repaired.sensitivity_raised)
        self.assertFalse(repaired.classification_correct)
        self.assertEqual(repaired.sensitive_actions, ["money"])
        self.assertAlmostEqual(repaired.duration_seconds, 90000, delta=1)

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
