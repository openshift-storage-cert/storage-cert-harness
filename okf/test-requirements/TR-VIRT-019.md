---
type: test-requirement
title: "TR-VIRT-019: Parallel VM Lifecycle at Progressive Scale"
description: >-
  Validate storage backend stability and latency under progressive-scale parallel
  VM lifecycle operations — create, resize, restart, snapshot, migrate, delete —
  with increasing VM counts.
tags: [openshift-virt, storage, vm, lifecycle, parallel, progressive, kube-burner, partner-level-3]
resource: TR-VIRT-019
timestamp: 2026-12-28T00:00:00Z
---

# TR-VIRT-019: Parallel VM Lifecycle at Progressive Scale

## Summary

Progressive-scale parallel VM lifecycle via the upstream
[virt-parallel](../workloads/virt-parallel.md) workload. Each iteration creates
N VMs with DataVolumes, resizes volumes, restarts VMs, snapshots, live-migrates every VM in the current iteration, and deletes all — then increments N by the configured step. Runs
until failure or `max-iterations` reached.

| Field | Value |
|-------|-------|
| Partner level | 3 |
| Verified | accepted |
| Automation tool | [kube-burner-ocp](../adapters/kube-burner-ocp.md) |
| SLA status | defined — `lifecycle_completion_time` ≤ 30 min when `vms = 20` |
| Checks status | defined — `parallel-lifecycle-20` (scenario) |

## Grading gates

`lifecycle_completion_time ≤ 30 min` applies when `vms=20`;
`parallel-lifecycle-20` requires the full create/resize/restart/snapshot/
migrate/delete lifecycle for 20 VMs with complete per-VM migration evidence.
Below 20-VM scale a clean run **skips** the check and the bar — not
certifiable.

## Risk & failure modes

- Cascading failures when parallel VM operations overwhelm virt-controller or CDI
- Storage backend collapse under concurrent resize + snapshot + migration I/O
- Migration QPS limits exceeded causing queue backup and timeouts
- Resource fragmentation preventing VM placement at higher scale tiers
- Non-linear latency degradation (fast at 5 VMs, fails at 50)

## Harness integration

- Catalog entry: `automation_tool: kube-burner-ocp virt-parallel`, `sla_count: 1`; param `vms` (required, default 20)
- Plan param `workload: virt-parallel` selects the subcommand
- Grading is a custom `virtParallelEvaluator`: `parallel-lifecycle-20` is graded from lifecycle evidence — per-VM created and migrated measurements matched by run UUID, job, namespace and VMI name; missing/malformed evidence → `error`; incomplete migration coverage or failed jobs → `fail`; a clean run below 20 VMs → `skip`. `lifecycle_completion_time` sums the job elapsed times. See [virt-parallel](../workloads/virt-parallel.md) and [parsed metrics](../output-schema/harness-parsed-metrics.md)
- Example plans: [smoke](../plans/tr-virt-019-parallel-vm-lifecycle-smoke.md), [bounded progressive + certification scale](../plans/tr-virt-019-parallel-vm-lifecycle.md)

## Cluster prerequisites

- OpenShift Virtualization (KubeVirt CRD)
- CDI (DataVolume CRD)
- VolumeSnapshotClass on the backend storage class (required for snapshot phase)
- ≥ 3 schedulable worker nodes (required for migration phase)

Preflight probes the host `virtctl` binary, the KubeVirt/CDI CRDs and the
storage class; the VolumeSnapshotClass and the ≥ 3 schedulable workers are
operator-verified prerequisites preflight does not check.

## Related

- Automation: [kube-burner-ocp](../adapters/kube-burner-ocp.md) → [virt-parallel](../workloads/virt-parallel.md)
- Output: [latency quantiles](../output-schema/latency-quantiles.md), [jobSummary](../output-schema/jobSummary.md)
- Pipeline: [stage flow](../pipeline/kube-burner-ocp-stages.md)
- Related TRs: TR-VIRT-010 (snapshot at scale); KB-level TR-VIRT-003 (sequential migration) and TR-VIRT-016 (resource limits) are not in the current 11-TR catalog
