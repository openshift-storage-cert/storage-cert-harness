# 0022. Observed workload evidence for grading

- **Status:** Proposed
- **Date:** 2026-12-13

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
cannot earn passing verdicts. A fixed-scale functional check verifies its own
population regardless of the applicable latency bar.

The FIO adapter collects guest latency and VM population. The array load
profile requires separate evidence for the same run. The partner workflow
supplies a requested profile and currently has no array load evidence provider,
so the published load-80 bars yield errors for both live runs and replay.

This refines [ADR-0006](0006-adopt-kb-export-v2-contract.md) and
[ADR-0013](0013-virtbench-drain-nodes-evacuation.md) without changing the KB export.

## Decision notes

### Options considered

- Match both plan and evidence. The plan selects intent and the tool output
  establishes the workload that can be graded.
- Match only plan settings or summary percentiles. Either can allow measurements
  from incomplete runs to qualify for full-scale certification.

### Consequences

Aggregate-only snapshot and migration artifacts may be insufficient for
certification. Smoke jobs may use their own threshold file with smoke conditions.
