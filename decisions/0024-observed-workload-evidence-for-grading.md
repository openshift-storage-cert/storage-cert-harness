# 0024. Observed workload evidence for grading

- **Status:** Proposed
- **Date:** 2026-12-28

## Context

A plan specifies what a tool should run. An incomplete run or replay can retain
those settings while measuring a smaller population and producing a fast result.

## Decision

Adapters record workload evidence in `TestResult.ObservedParams` and validate the
observed population and completion against the resolved workload. Evidence may
come from verified job summaries or individual measurements with distinct
identities, as required by the workload.

The generic grader selects a threshold bar by the resolved plan and verifies
its conditions against observed evidence before comparing the metric. An
applicable bar with missing or conflicting evidence yields an error. A metric
with no applicable bar remains report-only. Failed or incomplete workloads
cannot earn passing verdicts.

The plan and the thresholds file are the only controls over scale. Adapters hold
no certification counts: a population-dependent check can pass only when a
threshold bar covers both the planned and the observed scale, and is skipped
otherwise. Its verdict reports the observed scale, because catalog check ids and
expectations may name the certification count.

The virtbench drain log counts every VM on a node. Before draining, the adapter
therefore requires the target node to host exactly the planned test VMs and no
others. Replay cannot repeat this check and relies on the original run.

The FIO adapter collects guest latency and verifies VM population. For both
live runs and replay, it accepts `profile: load-80` as the operator's declaration
of externally applied array load. This declaration satisfies the profile
condition without separate telemetry.

This refines [ADR-0006](0006-adopt-kb-export-v2-contract.md) and
[ADR-0013](0013-virtbench-drain-nodes-evacuation.md) without changing the KB
export. Drain grading still reads only the drain log; the placement check is a
precondition, not a measurement.

## Decision notes

### Options considered

- Match both plan and evidence. The plan selects intent and the tool output
  establishes the workload that can be graded.
- Match only plan settings or summary percentiles. Either can allow measurements
  from incomplete runs to qualify for full-scale certification.
- Fix each check's scale in its adapter. This protects the count named in a check
  id, but a new bar or certification scale would need a code change.

### Consequences

Aggregate-only snapshot and migration artifacts, and FIO results without the run
summary, cannot be graded. Smoke jobs may use their own threshold file with smoke conditions,
so `pvc-1000-bound` can pass at a smaller scale that the file covers; the
observed count in the verdict distinguishes it. The drain target node must be
free of other VMs.
