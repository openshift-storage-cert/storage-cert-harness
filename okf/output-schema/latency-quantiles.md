---
type: output-schema
title: Latency quantile measurements
description: >-
  kube-burner-ocp *QuantilesMeasurement JSON files for PVC and pod phase latencies.
tags: [json, latency, quantiles, p99, p95, p50]
timestamp: 2026-12-28T00:00:00Z
---

# Latency Quantile Measurements

## Files (pvc-density)

| File | metricName prefix |
|------|-------------------|
| `pvcLatencyQuantilesMeasurement-pvc-density.json` | `pvcLatency` |
| `podLatencyQuantilesMeasurement-pvc-density.json` | `podLatency` |

Harness Collect walks the results tree and loads any file named `jobSummary.json`
or containing `Quantiles` in the filename. For virt-parallel runs it also
collects the `vmiLatencyMeasurement-*` / `vmimLatencyMeasurement-*` lifecycle
evidence files (see [virt-parallel](../workloads/virt-parallel.md)).

## Row shape

JSON **array** of quantile rows:

| Field | Type | Description |
|-------|------|-------------|
| `quantileName` | string | Phase or condition name |
| `metricName` | string | e.g. `pvcLatencyQuantilesMeasurement` |
| `jobName` | string | `pvc-density` |
| `P50`, `P95`, `P99` | float | Latency ms |
| `min`, `max`, `avg` | float | Distribution stats |
| `uuid` | string | Links to jobSummary |
| `timestamp` | string | ISO8601 |
| `metadata` | object | Cluster version metadata |

## pvcLatency quantileName values

| quantileName | Meaning |
|--------------|---------|
| `Pending` | Time in Pending phase |
| `Bound` | Time to reach Bound |
| `Lost` | Lost phase (usually 0) |
| `Resize` | Resize phase (usually 0) |

**Graded metric:** `Bound` P99 — mapped to `pvc_bind_latency` (bar ≤ 30 s at
1000 iterations).

## podLatency quantileName values

| quantileName | Meaning |
|--------------|---------|
| `PodScheduled` | Scheduled latency |
| `Initialized` | Initialized condition |
| `ContainersStarted` | Containers started |
| `PodReadyToStartContainers` | Ready to start containers |
| `ContainersReady` | Containers ready |
| `Ready` | Pod ready |

`Ready` P99 is diagnostic — not mapped to any catalog metric.

## Harness metric naming

`quantileMetricName` strips `QuantilesMeasurement` suffix and appends
`_` + `quantileName`:

- `pvcLatencyQuantilesMeasurement` + `Bound` → `pvcLatency_Bound`
- `podLatencyQuantilesMeasurement` + `Ready` → `podLatency_Ready`

Each becomes three `core.Metric` rows (p50, p95, p99) with `Unit: "ms"`.

Repeated quantile rows across jobs/iterations are reduced to the **maximum**
per metric+percentile (`worstLatencyMetrics`) — a conservative SLA input,
not a percentile recomputed over the combined population. Malformed arrays
can leave required metrics missing; they are graded as skip/error
downstream, never a silent pass.

## Links

- [harness-parsed-metrics](harness-parsed-metrics.md)
- Workload: [pvc-density](../workloads/pvc-density.md)
