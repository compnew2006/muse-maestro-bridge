# DSPy learning sidecar

[← Back to README](../README.md)

## DSPy learning sidecar (experiment)

`../sidecar/` is an offline, maestro-only Python/DSPy experiment: export a
metadata-only sample of assignment traces read-only from the maestro DB
(no titles, brief text, or member names), measure first-pass acceptance,
repair rounds, duration, and sensitivity-classification correctness, and
compile a candidate for the one `task.assign` brief template under hard
call/cost caps. Candidates return only via human review and the signed
update path — never a silent in-place edit. There are not yet enough
real labeled traces to claim learning; initial measurement is on
labeled synthetic data, and the sample-size gate is documented in
`../sidecar/README.md` (architecture, operation, experiment limits, and
the deferred dspy-go comparison).

See also [`sidecar/README.md`](../sidecar/README.md) and
[ADR-0007](adr/0007-dspy-learning-sidecar.md).
