"""Hard cost / call budget for optimization runs.

Caps are enforced in code, not just documented: every LM call goes
through Budget.charge() BEFORE it is made, and exceeding either cap
aborts the run. Defaults are deliberately small; raising them requires
explicit CLI flags, which land in the candidate manifest ledger.

No API keys live in this repo. The LM is configured from environment
variables at run time on the maestro account only (see cli.py); this
module never sees or stores a key value.
"""

from __future__ import annotations

from dataclasses import dataclass, field

DEFAULT_MAX_CALLS = 200
DEFAULT_MAX_USD = 5.00
# Conservative per-call estimate when token usage is unknown: assume a
# large prompt+completion at a mid-tier price. Overestimating is the
# safe direction for a cap.
DEFAULT_EST_USD_PER_CALL = 0.02


class BudgetExceeded(RuntimeError):
    pass


@dataclass
class Budget:
    max_calls: int = DEFAULT_MAX_CALLS
    max_usd: float = DEFAULT_MAX_USD
    est_usd_per_call: float = DEFAULT_EST_USD_PER_CALL
    calls: int = 0
    est_usd_spent: float = 0.0
    ledger: list[dict] = field(default_factory=list)

    def __post_init__(self) -> None:
        if self.max_calls <= 0 or self.max_usd <= 0 or self.est_usd_per_call < 0:
            raise ValueError("budget caps must be positive")

    def charge(self, purpose: str, est_usd: float | None = None) -> None:
        """Reserve one LM call; raise before the call if over cap."""
        cost = self.est_usd_per_call if est_usd is None else est_usd
        if self.calls + 1 > self.max_calls:
            raise BudgetExceeded(
                f"call cap reached: {self.calls}/{self.max_calls} (next: {purpose})"
            )
        if self.est_usd_spent + cost > self.max_usd:
            raise BudgetExceeded(
                f"cost cap reached: est ${self.est_usd_spent:.2f} + ${cost:.2f} "
                f"> ${self.max_usd:.2f} (next: {purpose})"
            )
        self.calls += 1
        self.est_usd_spent += cost
        self.ledger.append(
            {"purpose": purpose, "est_usd": round(cost, 6), "calls_so_far": self.calls}
        )

    def summary(self) -> dict:
        return {
            "max_calls": self.max_calls,
            "max_usd": self.max_usd,
            "est_usd_per_call": self.est_usd_per_call,
            "calls_used": self.calls,
            "est_usd_spent": round(self.est_usd_spent, 4),
            "ledger_entries": len(self.ledger),
        }
