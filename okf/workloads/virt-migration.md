---
type: workload
title: virt-migration
description: >-
  kube-burner-ocp workload that runs parallel VM live-migration batches and
  measures total migration duration (TR-VIRT-004).
tags: [vm, migration, live-migration, kube-burner-ocp, kubevirt, cdi]
timestamp: 2026-12-28T00:00:00Z
---

# virt-migration Workload

Upstream `kube-burner-ocp` subcommand `virt-migration`, driving parallel VM
live migrations against the backend storage class.

## CLI flags

| Flag | Required | Harness plan param |
|------|----------|--------------------|
| `--storage-class` | yes (from backend) | from `--backend` / plan `backend:` |
| `--iterations` | yes | `iterations` |
| `--iteration-vms` | yes | `iteration_vms` |
| `--data-volume-count` | no | `data_volume_count` |
| `--migration-qps` | no | `migration_qps` |
| `--worker-node` | no | `worker_node` |

The harness also appends `--local-indexing` and optional globals `--qps`,
`--burst`, `--gc`, `--timeout`.

## Cluster prerequisites

- KubeVirt / OpenShift Virtualization and CDI (probed in preflight)
- `virtctl` on the host PATH (probed in preflight)
- Migration-compatible storage and schedulable targets

## Metrics and grading (TR-VIRT-004)

- `total_migration_duration` (s) — the `migrate-vms` job's `elapsedTime`
- Check `jobs_passed` (capability): every kube-burner-ocp job passed with no
  execution errors
- Bars (`thresholds.json`): `total_migration_duration ≤ 10 min` when
  `concurrency: 20`; `≤ 30 min` when `concurrency: 50`

**Scope caveat:** the catalog's `concurrency` param (required, default 20)
is what the bars match on; the adapter does **not** derive `iteration_vms`
or `migration_qps` from it. Keep them consistent in the plan — the
`level3-internal-minimal.yaml` TR-VIRT-004 variants (`1-vm`, `2-vms`) set
`concurrency`, `iteration_vms` and `migration_qps` together. A mismatched
plan can be graded against a bar the run never exercised.

## Output

`jobSummary.json` (migrate-vms rows) and quantile files, collected per
[output schema](../output-schema/index.md) and mapped in
[parsed metrics](../output-schema/harness-parsed-metrics.md).

## Links

- Adapter: [kube-burner-ocp](../adapters/kube-burner-ocp.md)
- Pipeline: [stages](../pipeline/kube-burner-ocp-stages.md)
