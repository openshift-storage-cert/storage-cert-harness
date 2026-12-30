---
type: index
title: Storage Certification Harness Knowledge Bundle
description: >-
  Root index for OKF concepts covering the storage-cert-harness: TR-STOR-006,
  TR-VIRT-007 and TR-VIRT-019 in depth, plus a summary index of all 11
  catalog test requirements.
tags: [okf, storage-cert-harness, TR-STOR-006, TR-VIRT-007, TR-VIRT-019, kube-burner-ocp, virtbench]
timestamp: 2026-12-28T00:00:00Z
---

# Storage Certification Harness Knowledge Bundle

This bundle helps an agent understand, configure, run, and interpret
certification TRs with the storage-cert-harness. It covers three TRs in
depth — [TR-STOR-006](test-requirements/TR-STOR-006.md) via
[kube-burner-ocp](adapters/kube-burner-ocp.md) `pvc-density`,
[TR-VIRT-007](test-requirements/TR-VIRT-007.md) via the virtbench
`failure-recovery` scenario, and
[TR-VIRT-019](test-requirements/TR-VIRT-019.md) via `kube-burner-ocp
virt-parallel` — and indexes the remaining catalog TRs at summary level
([test requirements](test-requirements/index.md)).

## Start here

| Goal | Concept |
|------|---------|
| What is being certified? | [Test requirements](test-requirements/index.md) |
| How does the harness run it? | [kube-burner-ocp adapter](adapters/kube-burner-ocp.md) |
| What does upstream execute? | [Workloads](workloads/index.md) |
| Which YAML plan to use? | [Test plans](plans/index.md) |
| What JSON comes back? | [Output schema](output-schema/index.md) |
| Stage-by-stage flow | [Pipeline stages](pipeline/kube-burner-ocp-stages.md) |
| How do I run it? | [Playbooks](playbooks/index.md) |

## Concept directories

- [test-requirements/](test-requirements/index.md) — all 11 catalog TRs; deep pages for the covered trio
- [adapters/](adapters/index.md) — registered automation tools
- [workloads/](workloads/index.md) — kube-burner-ocp workload subcommands
- [plans/](plans/index.md) — shipped harness test plans
- [output-schema/](output-schema/index.md) — raw and parsed result formats
- [pipeline/](pipeline/index.md) — adapter execution pipeline
- [playbooks/](playbooks/index.md) — live run steps

## Quick check (offline)

Validate the KB export pair without a cluster:

```bash
bin/harness validate --catalog catalog.json --thresholds thresholds.json
```

Live runs: see the [pvc-density playbook](playbooks/run-live-pvc-density.md).
The harness writes `report.json`, `report.md`, `report.junit.xml`,
`report.junit.flat.xml` and `report.html` — a clean process exit does not by
itself mean the suite is certifiable; read the report summary
(`status` / `health` / `certifiable`).
