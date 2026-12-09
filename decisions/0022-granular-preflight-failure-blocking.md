# 0022. Granular preflight failure blocking

- **Status:** Accepted
- **Date:** 2026-12-08

## Context

Before this change, any preflight error failed the entire job—all selected TRs produced error verdicts, even those unaffected by the failed check. For example, if TR-VIRT-010 required a snapshot CRD that was missing, both TR-VIRT-010 and an unrelated TR-STOR-006 in the same job would fail with preflight errors.

This all-or-nothing approach prevented the harness from reporting partial results when some TRs could run successfully while others were blocked by missing dependencies.

## Decision

Preflight findings can now specify which TRs they block via `Finding.BlocksTRs []string`:

- **Empty `BlocksTRs`**: the finding blocks the entire job (all TRs fail)
- **Non-empty `BlocksTRs`**: only the listed TRs are blocked

The orchestrator partitions TRs into blocked and runnable sets. Blocked TRs receive skip verdicts with the preflight failure reason. Runnable TRs proceed through the pipeline normally. If all TRs are blocked, the pipeline stops; otherwise it continues with the runnable subset.

### Invariants

- A TR blocked by preflight must produce skip verdicts (outcome: skip) for all its scorable items (SLAs and checks)
- Skip verdicts block certification (certifiable = false) just as error verdicts do
- Blocked TRs appear in the final report with their skip verdicts; they are never omitted
- Later pipeline stage errors must preserve already-accumulated skip verdicts for blocked TRs

## Decision notes

### Options considered

#### Chosen: Granular blocking via `BlocksTRs` field

- Tool adapters specify exactly which TRs each check blocks
- Allows partial job execution when dependencies are missing for only some TRs
- Key tradeoff: requires tool adapters to identify blocking scope per check

#### Rejected: Continue failing entire job

- Simpler implementation
- Rejected: wastes cluster time and obscures which TRs have real issues vs. collateral damage

#### Rejected: Skip all TRs on any preflight failure

- Avoids error verdicts but loses information about what actually failed
- Rejected: certification policy requires distinguishing "couldn't run" (skip) from "ran and failed" (fail/error)

### Consequences

#### Benefits

- Partial results when some TRs are runnable—better cluster utilization and faster feedback
- Report clearly distinguishes blocked TRs (skip) from failed TRs (fail/error)
- Multi-TR jobs can proceed when only a subset has missing dependencies

#### Costs

- Tool adapters must set `BlocksTRs` on error findings; forgetting leaves legacy all-fail behavior
- Orchestrator logic more complex (partition, preserve skip verdicts across stages)

#### Open work

- Preflight cache (CheckOnce) needs race-condition and transient-failure handling
- Some tool checks do not yet populate `BlocksTRs` and fall back to blocking entire job
