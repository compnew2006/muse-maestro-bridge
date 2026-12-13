"""DSPy program for the one assignment template.

Maestro-only, offline batch: this module is never imported by the Go
runtime and never runs at task-execution time. It compiles a candidate
brief-composition program from historical examples whose assignments
were accepted first-pass, scoring generated briefs with the structural
rubric (template.py). The outcome metric judges candidates only after
deployment, on real tasks.

DSPy is an optional dependency of the sidecar: export/measure/synth run
on the standard library alone. Optimization needs ``pip install dspy``
(see ../requirements.txt). Every LM call during compile/evaluate is
charged against the Budget before the call is made, so caps abort the
run mid-flight rather than being checked after the money is spent.
"""

from __future__ import annotations

from .budget import Budget
from .schema import Example
from .template import BASELINE_TEMPLATE, Brief, render_candidate_template, rubric_score


class DSPyUnavailable(RuntimeError):
    pass


def _import_dspy():
    try:
        import dspy
    except ImportError as exc:
        raise DSPyUnavailable(
            "dspy is not installed; run: pip install -r sidecar/requirements.txt"
        ) from exc
    return dspy


def trainset_from(examples: list[Example]) -> list[Example]:
    """Demonstrations come only from first-pass-accepted assignments:
    the template should imitate briefs that needed no repair."""
    return [e for e in examples if e.labeled and e.first_pass_accept]


def build_program(dspy):
    class ComposeAssignmentBrief(dspy.Signature):
        """Compose one task.assign brief from categorical task features.

        goal: outcome that counts as done, and why it matters.
        scope_of_work: explicit bounds, out-of-scope items, stop condition.
        deliverable: concrete artifact plus how a reviewer verifies it
        from evidence, not the executor's word.
        classification_reason: why this sensitivity, naming listed
        sensitive actions or stating the approved list was checked.
        """

        task_features: str = dspy.InputField(
            desc="categorical features: sensitivity, side-effect class, "
            "assignment mode, sensitive actions, deadline, attempt"
        )
        goal: str = dspy.OutputField()
        scope_of_work: str = dspy.OutputField()
        deliverable: str = dspy.OutputField()
        classification_reason: str = dspy.OutputField()

    return dspy.Predict(ComposeAssignmentBrief)


def _budgeted(lm, budget: Budget):
    """Wrap the LM so every call is charged BEFORE it is made.

    A DSPy callback cannot enforce this: callback exceptions are
    swallowed by the framework (verified against dspy 3.5), so the cap
    would be documented but not binding. Charging in __call__ raises
    BudgetExceeded through the optimizer and aborts the run.
    """
    cls = type(lm)

    class BudgetedLM(cls):  # type: ignore[valid-type,misc]
        def __call__(self, *args, **kwargs):
            budget.charge("lm-call")
            return super().__call__(*args, **kwargs)

        async def acall(self, *args, **kwargs):
            budget.charge("lm-call")
            return await super().acall(*args, **kwargs)

    lm.__class__ = BudgetedLM
    return lm


def _metric(example, pred, trace=None):
    brief = Brief(
        goal=getattr(pred, "goal", "") or "",
        scope_of_work=getattr(pred, "scope_of_work", "") or "",
        deliverable=getattr(pred, "deliverable", "") or "",
        classification_reason=getattr(pred, "classification_reason", "") or "",
    )
    sensitivity = "normal"
    for part in str(getattr(example, "task_features", "")).split(";"):
        if part.strip().startswith("sensitivity="):
            sensitivity = part.strip().split("=", 1)[1]
    return rubric_score(brief, sensitivity)


def compile_candidate(
    examples: list[Example],
    budget: Budget,
    lm=None,
    optimizer: str = "bootstrap",
    max_demos: int = 4,
) -> dict:
    """Compile a candidate template. Returns template text + evidence.

    ``lm`` must be supplied by the caller (DummyLM offline, or a real LM
    built from environment config in cli.py). This function never reads
    keys and never defaults to a network model.
    """
    dspy = _import_dspy()
    if lm is None:
        raise ValueError("an explicit LM is required (DummyLM offline or env-configured)")
    train = trainset_from(examples)
    if len(train) < 4:
        raise ValueError(
            f"only {len(train)} first-pass-accepted examples; need at least 4 "
            "to bootstrap demonstrations (see README sample-size notes)"
        )

    lm = _budgeted(lm, budget)

    dspy.configure(lm=lm)
    program = build_program(dspy)
    dspy_train = [
        dspy.Example(task_features=e.feature_text()).with_inputs("task_features")
        for e in train
    ]
    if optimizer == "bootstrap":
        opt = dspy.BootstrapFewShot(
            metric=_metric,
            metric_threshold=0.8,
            max_bootstrapped_demos=max_demos,
            max_labeled_demos=max_demos,
            max_rounds=1,
        )
    elif optimizer == "mipro":
        # MIPROv2 searches instructions too; it spends far more calls, so
        # it is opt-in and still bounded by the same budget wrapper.
        opt = dspy.MIPROv2(metric=_metric, auto="light", num_threads=1)
    else:
        raise ValueError(f"unknown optimizer {optimizer!r} (bootstrap|mipro)")

    compiled = opt.compile(program, trainset=dspy_train)

    demos = []
    for demo in getattr(compiled, "demos", []) or []:
        demos.append(
            {
                name: str(getattr(demo, name, "") or "")
                for name in (
                    "task_features",
                    "goal",
                    "scope_of_work",
                    "deliverable",
                    "classification_reason",
                )
            }
        )
    template_text = render_candidate_template(BASELINE_TEMPLATE, demos)
    return {
        "template_text": template_text,
        "optimizer": optimizer,
        "n_train_first_pass": len(train),
        "n_demos": len(demos),
        "demos": demos,
    }


def dummy_lm(n_answers: int = 512):
    """Offline LM returning a rubric-complete brief; zero network, zero cost.

    Exists so the full compile pipeline is testable and demonstrable
    before any real traces or LM budget exist. Candidates compiled with
    it are plumbing proofs, labeled as such in the manifest.
    """
    dspy = _import_dspy()
    from dspy.utils import DummyLM

    answer = {
        "goal": "Deliver the assigned outcome so the reviewer can accept it first-pass.",
        "scope_of_work": "In scope: only the named work. Out of scope: anything "
        "not named; stop and escalate if the work grows beyond this brief.",
        "deliverable": "A report with evidence (files and checkable results) "
        "the reviewer can verify independently.",
        "classification_reason": "Sensitivity as classified; the approved "
        "sensitive-action list was checked.",
    }
    return DummyLM([dict(answer) for _ in range(n_answers)])
