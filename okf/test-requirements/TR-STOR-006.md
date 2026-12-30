---
type: test-requirement
title: "TR-STOR-006: PVC Density and Provisioning"
description: >-
  Validate PersistentVolumeClaim provisioning density — storage backend bind
  latency and capacity under high PVC counts.
tags: [openshift-virt, odf, storage, pvc, provisioning, density, kube-burner, partner-level-3]
resource: TR-STOR-006
timestamp: 2026-12-28T00:00:00Z
---

# TR-STOR-006: PVC Density and Provisioning

## Summary

High-density PVC provisioning via the upstream
[pvc-density](../workloads/pvc-density.md) workload. Creates pods with
PersistentVolumeClaims using a configurable storage class and claim size
(catalog default **1Gi**). Measures provisioner throughput, PVC bind latency, and
system stability under bulk volume creation — independent of VM workloads.

| Field | Value |
|-------|-------|
| Partner level | 3 |
| Verified | accepted |
| Automation tool | [kube-burner-ocp](../adapters/kube-burner-ocp.md) |
| SLA status | defined — `pvc_bind_latency` p99 ≤ 30 s when `iterations = 1000` |
| Checks status | defined — `pvc-1000-bound` (suite) |

## Grading gates

SLA `pvc_bind_latency@p99 ≤ 30 s` applies when `iterations: 1000`; check
`pvc-1000-bound` requires all requested PVCs to reach Bound (job passed, no
execution errors, `jobIterations > 0`, `waitWhenFinished`, `verifyObjects`,
`errorOnVerify`). A run below the bar's scope skips the SLA and is **not
certifiable**. Mapped metrics: `pvc_bind_latency` (Bound p99),
`pvc_requested_count`.

## Risk & failure modes

- Provisioner cannot keep pace with bulk PVC creation → scheduling backlog
- Backend volume-count / metadata limits
- Non-linear PVC bind latency growth as total PVC count rises
- CSI driver connection pool exhaustion under concurrent provision/attach

## Harness integration

- Catalog entry: `automation_tool: kube-burner-ocp pvc-density`, `sla_count: 1`, `checks_count: 1`
- Params: `workload` (default `pvc-density`), `iterations` (required, default 1000), `claim_size` (default `1Gi`)
- Plan param `workload: pvc-density` selects the subcommand
- Grading via `NativeOrGraded("native:jobs_passed", …)` — the TR has SLAs and checks, so grading always takes the graded path: report items are `sla:pvc_bind_latency@p99` and `check:pvc-1000-bound` (no `native:` item is emitted). The parser also maps `pvc_requested_count` (see [parsed metrics](../output-schema/harness-parsed-metrics.md))
- Example plans: [full scale](../plans/tr-stor-006-pvc-density.md), [smoke](../plans/tr-stor-006-pvc-density-smoke.md)

## Related

- Automation: [kube-burner-ocp](../adapters/kube-burner-ocp.md) → [pvc-density](../workloads/pvc-density.md)
- Output: [latency quantiles](../output-schema/latency-quantiles.md), [jobSummary](../output-schema/jobSummary.md)
- Pipeline: [stage flow](../pipeline/kube-burner-ocp-stages.md)
