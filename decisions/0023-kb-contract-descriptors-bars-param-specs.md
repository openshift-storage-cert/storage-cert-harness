# 0023. KB export refinement: descriptors, bars, and parameter specs

- **Status:** Accepted
- **Date:** 2026-12-28

## Context

[ADR-0006](0006-adopt-kb-export-v2-contract.md) adopted the v2.0 two-file
contract but left both files carrying the same SLA/check shapes. Grading
needed to distinguish "what is measured" from "what passing means", declare
which tools can measure a metric, and state the parameters a run must supply.
The export evolved accordingly. Much of the code cites this change as
"ADR-0013" even though that number belongs to the virtbench drain decision;
this record gives the refinement a real home.

## Decision

- **`catalog.json` is the descriptor document.** Per TR: `sla[]` descriptors
  (metric, type, unit, percentile, `measured_by`) carrying no gate values;
  `checks[]` descriptors (id, kind, name, expectation, free-text
  steps/suite); and a `params` spec mapping each parameter name to
  `required` and `default`. The catalog is publishable: a gate value must
  never appear in it.
- **`thresholds.json` is the bar document.** Per TR: `sla[]` bars (metric,
  percentile, operator, value, unit, condition, `when`). Check descriptors
  no longer appear in thresholds — they live in the catalog.
- **Bar matching is conditional.** The grader pairs a descriptor with the one
  bar whose `when` map is a subset of the resolved run parameters;
  descriptors without a matching bar skip with a reason rather than pass or
  fail. `measured_by` declares which automation tools produce a metric; the
  generic grader uses it for measurability instead of tool-side
  `Applicable` hooks (which are retired — see
  [ADR-0008](0008-scenario-table-and-unit-normalization.md)).
- **Parameters resolve in order:** catalog defaults, then plan overrides,
  then variant params
  ([ADR-0016](0016-named-plan-variants.md)). A required parameter with no
  default must be supplied by the plan; the orchestrator screens for it
  before setup.
- **Tool resolution tolerates qualifiers.** `automation_tool` may carry a
  workload qualifier (e.g. `kube-burner-ocp pvc-density`); resolution tries
  an exact registry-name match first, then the integration whose `Provides`
  contains the TR id (`orchestrator.ResolveTool`).
- `kb.Join` still enforces matching schema versions, the same KB commit, and
  1:1 id parity (ADR-0006). Unit-normalized comparison (ADR-0008) is
  unchanged.

## Decision notes

### Options considered

- **Descriptor/bar split (chosen):** keeps the catalog publishable and makes
  conditional gates explicit; requires both files to be updated together.
- **Gate values in the catalog:** breaks publishability and re-creates the
  secrecy problem [ADR-0017](0017-thresholds-are-publicly-accessible.md)
  removed.
- **Tool-side measurability hooks:** couple the core grader to tools;
  `measured_by` makes measurability data.

### Consequences

Report measurements are filtered to catalog descriptors; unmatched bars are
visible as explained skips. `core.Check` models id/kind/name/expectation (and
related fields) but drops the free-text `steps`/`suite` detail at load; the
catalog carries it for readers. The JSON Schemas in `schemas/` still describe
the pre-split shapes and need a follow-up update. Source comments that
pointed at "ADR-0013" for this behavior now point here.

Related: [ADR-0006](0006-adopt-kb-export-v2-contract.md),
[ADR-0008](0008-scenario-table-and-unit-normalization.md),
[ADR-0016](0016-named-plan-variants.md).
