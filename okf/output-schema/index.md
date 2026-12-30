---
type: index
title: Output Schema
description: Index of kube-burner-ocp raw JSON artifacts and harness-parsed metrics.
tags: [output, schema, metrics, json]
timestamp: 2026-12-28T00:00:00Z
---

# Output Schema

## Raw kube-burner-ocp artifacts

Collected from each run's unique per-attempt subdirectory (not a
deterministic `{TR-ID}/` layout): `jobSummary.json`, any `*Quantiles*` file,
plus the virt-parallel lifecycle evidence files `vmiLatencyMeasurement-*` /
`vmimLatencyMeasurement-*` (see [virt-parallel](../workloads/virt-parallel.md)).
Per-TR file attribution is kept via `LogBundle.RefsByTR`.

| File | Concept |
|------|---------|
| [jobSummary.json](jobSummary.md) | Per-job pass/fail and config |
| [latency quantiles](latency-quantiles.md) | PVC and pod latency P50/P95/P99 |

## Harness-parsed

| Concept | Description |
|---------|-------------|
| [harness-parsed-metrics](harness-parsed-metrics.md) | `core.TestResult` from `ParseResults` |

## Reports

The run emits `report.json`, `report.md`, `report.junit.xml`,
`report.junit.flat.xml` (Checkup profile v1) and `report.html`.

Flow: Collect → Parse → Grader ([kube-burner-ocp adapter](../adapters/kube-burner-ocp.md)).
