"""Outcome metric and aggregate measurement.

The metric the experiment optimizes for, per assignment:

    score = 0.45 * first_pass_accept
          + 0.25 * (1 - repair_rounds / (MaxRepairRounds + 1))
          + 0.15 * duration_score        (faster is better, log-scaled)
          + 0.15 * classification_correct

Weights are documented, not tuned: first-pass acceptance is the primary
signal (a brief that needed no repair), repair rounds are its graded
form, duration and sensitivity correctness are secondary guards. A
candidate template that trades sensitivity correctness for speed must
not win, so classification correctness is also reported separately and
gated in candidate review (see README).
"""

from __future__ import annotations

import math
import statistics
from dataclasses import dataclass

from .schema import Example

MAX_REPAIR_ROUNDS = 2  # internal/store/reviews.go MaxRepairRounds
WEIGHTS = {
    "first_pass": 0.45,
    "repair": 0.25,
    "duration": 0.15,
    "classification": 0.15,
}
# Duration reference: 1h scores ~1, 24h ~0.5, a week ~0. Log scale so a
# single stuck task cannot dominate the mean.
_DURATION_REF_SECONDS = 3600.0


def duration_score(seconds: float | None) -> float:
    if seconds is None or seconds <= 0:
        return 0.5  # unknown: neutral, neither rewarded nor punished
    return max(0.0, min(1.0, 1.0 - math.log10(seconds / _DURATION_REF_SECONDS) / 2.2))


def example_score(ex: Example) -> float | None:
    """Composite outcome score in [0, 1]; None when unlabeled."""
    if not ex.labeled:
        return None
    repair = ex.repair_rounds or 0
    return (
        WEIGHTS["first_pass"] * (1.0 if ex.first_pass_accept else 0.0)
        + WEIGHTS["repair"] * (1.0 - min(repair, MAX_REPAIR_ROUNDS + 1) / (MAX_REPAIR_ROUNDS + 1))
        + WEIGHTS["duration"] * duration_score(ex.duration_seconds)
        + WEIGHTS["classification"] * (1.0 if ex.classification_correct else 0.0)
    )


@dataclass
class Report:
    n_total: int
    n_labeled: int
    synthetic: bool
    first_pass_rate: float | None
    mean_repair_rounds: float | None
    median_duration_seconds: float | None
    classification_accuracy: float | None
    mean_score: float | None

    def render(self) -> str:
        def fmt(v: float | None, spec: str = ".3f") -> str:
            return "n/a" if v is None else format(v, spec)

        label = "SYNTHETIC (labeled, not real traces)" if self.synthetic else "real export"
        return "\n".join(
            [
                f"provenance: {label}",
                f"examples: {self.n_total} total, {self.n_labeled} labeled (reached review)",
                f"first-pass accept rate: {fmt(self.first_pass_rate)}",
                f"mean repair rounds: {fmt(self.mean_repair_rounds)}",
                f"median duration seconds: {fmt(self.median_duration_seconds, '.0f')}",
                f"sensitivity classification accuracy (no later raise): "
                f"{fmt(self.classification_accuracy)}",
                f"mean composite score: {fmt(self.mean_score)}",
            ]
        )


def measure(examples: list[Example]) -> Report:
    labeled = [e for e in examples if e.labeled]
    durations = [e.duration_seconds for e in labeled if e.duration_seconds]
    scores = [s for e in labeled if (s := example_score(e)) is not None]
    return Report(
        n_total=len(examples),
        n_labeled=len(labeled),
        synthetic=any(e.synthetic for e in examples),
        first_pass_rate=(
            sum(1 for e in labeled if e.first_pass_accept) / len(labeled) if labeled else None
        ),
        mean_repair_rounds=(
            statistics.fmean(e.repair_rounds or 0 for e in labeled) if labeled else None
        ),
        median_duration_seconds=statistics.median(durations) if durations else None,
        classification_accuracy=(
            sum(1 for e in labeled if e.classification_correct) / len(labeled)
            if labeled
            else None
        ),
        mean_score=statistics.fmean(scores) if scores else None,
    )


def required_sample_size(
    baseline_rate: float,
    detectable_delta: float = 0.10,
    alpha: float = 0.05,
    power: float = 0.80,
) -> int:
    """Per-group n to detect a first-pass-rate improvement (two-proportion
    normal approximation, two-sided alpha). This is the number of labeled
    assignments needed in EACH of baseline and candidate arms before an
    improvement claim is statistically meaningful.
    """
    if not 0 < baseline_rate < 1:
        raise ValueError("baseline_rate must be in (0, 1)")
    p2 = baseline_rate + detectable_delta
    if not 0 < p2 < 1:
        raise ValueError("baseline_rate + delta must be in (0, 1)")
    # Standard normal quantiles for the supported alpha/power grid; fall
    # back to Acklam's approximation otherwise.
    z_alpha = _z(1 - alpha / 2)
    z_power = _z(power)
    p_bar = (baseline_rate + p2) / 2
    num = (
        z_alpha * math.sqrt(2 * p_bar * (1 - p_bar))
        + z_power * math.sqrt(baseline_rate * (1 - baseline_rate) + p2 * (1 - p2))
    ) ** 2
    return math.ceil(num / detectable_delta**2)


def _z(p: float) -> float:
    """Inverse standard normal CDF (Acklam's rational approximation)."""
    a = [-3.969683028665376e01, 2.209460984245205e02, -2.759285104469687e02,
         1.383577518672690e02, -3.066479806614716e01, 2.506628277459239e00]
    b = [-5.447609879822406e01, 1.615858368580409e02, -1.556989798598866e02,
         6.680131188771972e01, -1.328068155288572e01]
    c = [-7.784894002430293e-03, -3.223964580411365e-01, -2.400758277161838e00,
         -2.549732539343734e00, 4.374664141464968e00, 2.938163982698783e00]
    d = [7.784695709041462e-03, 3.224671290700398e-01, 2.445134137142996e00,
         3.754408661907416e00]
    p_low, p_high = 0.02425, 1 - 0.02425
    if p < p_low:
        q = math.sqrt(-2 * math.log(p))
        return (((((c[0] * q + c[1]) * q + c[2]) * q + c[3]) * q + c[4]) * q + c[5]) / \
            ((((d[0] * q + d[1]) * q + d[2]) * q + d[3]) * q + 1)
    if p > p_high:
        q = math.sqrt(-2 * math.log(1 - p))
        return -(((((c[0] * q + c[1]) * q + c[2]) * q + c[3]) * q + c[4]) * q + c[5]) / \
            ((((d[0] * q + d[1]) * q + d[2]) * q + d[3]) * q + 1)
    q = p - 0.5
    r = q * q
    return (((((a[0] * r + a[1]) * r + a[2]) * r + a[3]) * r + a[4]) * r + a[5]) * q / \
        (((((b[0] * r + b[1]) * r + b[2]) * r + b[3]) * r + b[4]) * r + 1)
