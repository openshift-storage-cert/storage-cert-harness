---
type: automation-tool
title: kube-burner-ocp harness adapter
description: >-
  storage-cert-harness adapter for kube-burner-ocp — many workloads, one tool
  integration; workload selected per TR via plan params.
tags: [kube-burner-ocp, adapter, openshift, benchmark]
resource: internal/tools/kubeburnerocp
timestamp: 2026-12-28T00:00:00Z
---

# kube-burner-ocp Adapter

## Registration

Registered in `internal/tools/kubeburnerocp/kubeburner.go` via
`registry.Register(stages.ToolIntegration{...})`.

| Property | Value |
|----------|-------|
| Name | `kube-burner-ocp` |
| Execution | Host `kube-burner-ocp` binary from `PATH` (tools execute as host binaries — `decisions/0024`) |
| Provides | [TR-STOR-006](../test-requirements/TR-STOR-006.md), TR-VIRT-004, [TR-VIRT-019](../test-requirements/TR-VIRT-019.md) |
| Parallel safe | `false` |
| Exclusivity groups | `kube-burner`, `cdi`, `storage` |

The harness executes the released `kube-burner-ocp` binary directly from
`PATH`. The published harness image packages that binary (and `virtctl`)
via the digest-pinned harness-builder base; no nested tool container is used.

## Stages implemented

| Stage | Type | Role |
|-------|------|------|
| Preflight | `preflight` | Tool-level checks (binary, storage class) cached via `CheckOnce`; per-TR param validation blocking only the affected TR (`BlocksTRs`); workload prereqs (host `virtctl`, KubeVirt/CDI CRDs) |
| Provision | `provisioner` | Create `{WorkDir}/kubeburner-results/` |
| Run | `runner` | Invoke the workload subcommand per TR into a unique per-attempt subdirectory |
| Collect | `collector` | Gather `jobSummary.json`, `*Quantiles*`, `vmi/vmimLatencyMeasurement-*` with per-TR attribution (`RefsByTR`) |
| Parse | `parser` | Map to [harness metrics](../output-schema/harness-parsed-metrics.md) |
| Teardown | `teardown` | No-op — workload native GC |

Full flow: [pipeline/kube-burner-ocp-stages.md](../pipeline/kube-burner-ocp-stages.md).

## Workloads supported

Defined in `workloadSpecs` (`workloads.go`):

| Plan `workload` param | Subcommand | TR | Extra host binaries | Cluster prereqs |
|-----------------------|------------|-----|---------------------|-----------------|
| `pvc-density` | `pvc-density` | TR-STOR-006 | — | — |
| `virt-migration` | `virt-migration` | TR-VIRT-004 | `virtctl` | KubeVirt, CDI |
| `virt-parallel` | `virt-parallel` | TR-VIRT-019 | `virtctl` | KubeVirt, CDI |

Adding a workload = new `workloadSpec` entry + `testdata/` golden parse
tests — no engine changes.

## Grading / evaluators

| TR | Evaluator | What grades |
|----|-----------|--------------|
| TR-STOR-006 | `grader.NativeOrGraded("native:jobs_passed", …)` | Always the graded path (SLAs/checks exist): items are `sla:pvc_bind_latency@p99` — graded only when `iterations` matches the bar's `when` scope (1000) — and `check:pvc-1000-bound`; native = all jobs passed with no execution errors |
| TR-VIRT-004 | Built-in grader (no custom evaluator) | `total_migration_duration` bars at `concurrency` 20/50; `jobs_passed` check |
| TR-VIRT-019 | Custom `virtParallelEvaluator` | `parallel-lifecycle-20` from lifecycle evidence; `lifecycle_completion_time` ≤ 30 min when `vms=20` |

## Plan parameters

Resolved from catalog defaults + plan `overrides.<TR-ID>` into
`Params{Workload, Raw}`.

- pvc-density: `workload`, `iterations`, `claim_size` (catalog defaults:
  `iterations: 1000`, `claim_size: 1Gi`); optional `container_image`.
- virt-migration: `iterations`, `iteration_vms` required; `data_volume_count`,
  `migration_qps`, `worker_node` optional.
- virt-parallel: see [virt-parallel](../workloads/virt-parallel.md) for the
  normalization rules (`vms` pins `initial_vms`; `max_iterations` must be
  positive; `skip_*` must be false).
- Globals: `qps`, `burst`, `gc`, `timeout`.

Storage class is **not** a plan param — it comes from the active backend
(`rc.Backend.StorageClass`) → `--storage-class-name` (pvc-density) or
`--storage-class` (virt-migration, virt-parallel). Without a backend,
preflight passes silently; the failure surfaces in the Run stage
(`workload … requires storage_class`), recorded as a per-TR run error.

## Duplicate workload handling

If multiple TRs in one job share the same `workload`, only the first runs;
others are **skipped** (shared namespace). Recorded as `Native: skip`.

## Links

- TRs: [TR-STOR-006](../test-requirements/TR-STOR-006.md), [TR-VIRT-019](../test-requirements/TR-VIRT-019.md)
- Workloads: [pvc-density](../workloads/pvc-density.md), [virt-migration](../workloads/virt-migration.md), [virt-parallel](../workloads/virt-parallel.md)
- Plans: [index](../plans/index.md)
- Output: [output-schema](../output-schema/index.md)
