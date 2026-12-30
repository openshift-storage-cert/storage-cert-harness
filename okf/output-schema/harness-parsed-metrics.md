---
type: output-schema
title: Harness parsed TestResult
description: >-
  core.TestResult produced by kubeburnerocp.ParseResults per workload —
  metrics, checks, native outcome, lifecycle evidence.
tags: [harness, TestResult, grading]
timestamp: 2026-12-28T00:00:00Z
---

# Harness Parsed Metrics

## Function

`kubeburnerocp.ParseResults(workload, trID, data)` in `parse.go` — one call
per TR run, then the selected workload's result mapper runs.

## TestResult fields

| Field | Value |
|-------|-------|
| `TRID` | the TR id |
| `Native` | `pass` iff every `jobSummary.json` row has `passed: true` **and** empty `executionErrors`; else `fail` |
| `Checks` | always `jobs_passed`; plus per-workload mapped checks (below) |
| `Metrics` | every quantile row as `{metric}_{quantileName}` p50/p95/p99 (ms), reduced to the max per name+percentile+unit; plus mapped workload metrics |
| `Artifacts` | empty at parse time for this tool; evidence references flow via `LogBundle.RefsByTR` onto the execution |
| `Raw` | `{"jobSummary": [...], "lifecycle": <evidence — virt-parallel only>}` |

## Per-workload mapping

| Workload | Added checks | Added metrics |
|----------|--------------|---------------|
| `pvc-density` | `pvc-1000-bound` (pass iff the job passed, no execution errors, `jobIterations > 0`, `waitWhenFinished`, `verifyObjects`, `errorOnVerify`) | `pvc_requested_count` (= jobIterations), `pvc_bind_latency`@p99 (Bound, ms) |
| `virt-migration` | — | `total_migration_duration` (migrate-vms elapsedTime, s) |
| `virt-parallel` | `parallel-lifecycle-20` (skip on a clean run below 20-VM scale) | `lifecycle_completion_time` (summed job elapsed, s), `migration_expected_count`, `migration_completed_count` |

## Worst-latency reduction

Repeated quantile rows across jobs/iterations are reduced to the **maximum**
per metric+percentile+unit (`worstLatencyMetrics`) — a conservative SLA
input, not a percentile recomputed over the combined population.

## Grading

- TR-STOR-006 — graded via `NativeOrGraded("native:jobs_passed", …)`:
  `sla:pvc_bind_latency@p99 ≤ 30 s` is graded only when the run's
  `iterations` matches the bar's `when` scope (1000); below scope the bar
  skips (making the run not certifiable), while `check:pvc-1000-bound`
  grades at any scale on a clean run. No `native:` verdict item is emitted.
- TR-VIRT-019 — custom `virtParallelEvaluator` grades
  `check:parallel-lifecycle-20` from lifecycle evidence; missing/malformed
  evidence → `error`; incomplete coverage or failed jobs → `fail`.
- TR-VIRT-004 — built-in grader; `total_migration_duration` bars apply at
  `concurrency` 20/50.

## Parser skip conditions

Per-TR in `parser.Parse`:

- Duplicate workload in the job → `Native: skip`, raw `{"skipped": "…"}`
- No `jobSummary.json` → fail verdict carrying the run error
- Empty data map → parse error

## Links

- Raw inputs: [jobSummary](jobSummary.md), [latency quantiles](latency-quantiles.md)
- Tool: [kube-burner-ocp](../adapters/kube-burner-ocp.md)
- TRs: [TR-STOR-006](../test-requirements/TR-STOR-006.md), [TR-VIRT-019](../test-requirements/TR-VIRT-019.md)
