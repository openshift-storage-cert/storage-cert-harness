---
type: test-plan
title: TR-VIRT-019 plans — bounded progressive and certification scale
description: >-
  How to run TR-VIRT-019 — no dedicated plan ships; the virt-parallel param
  rules, a bounded progressive soak example and the certification-scale run.
tags: [plan, TR-VIRT-019, virt-parallel]
timestamp: 2026-12-28T00:00:00Z
---

# TR-VIRT-019 Plans

**No `plans/tr-virt-019-*.yaml` ships any more.** Param rules first
(`virt-parallel` normalization): catalog `vms` (required, default 20) **pins
`initial_vms`** — they must match when both are set, and `vms` wins; unset
`max_iterations` defaults to 1 and must be an explicit **positive** integer
("run until failure" is impossible); every `skip_*_job` param must be absent
or `false` — migration cannot be skipped for certification.

## Bounded progressive soak (not certifiable — the timing bar needs `vms: 20`)

Local plan file (never commit site backends):

```yaml
schema_version: "1"
name: tr-virt-019-soak
backend: <your-backend>
concurrency: 1
select:
  ids: [TR-VIRT-019]
overrides:
  TR-VIRT-019:
    workload: virt-parallel
    vms: 5
    initial_vms: 5
    increment: 5
    data_volume_count: 9
    max_iterations: 4
    namespace: tr-virt-019-local
    timeout: 60m
```

Expected distinct migrations = Σ(i=0..3)(5+5i) = 50; the final iteration
reaches 20 VMs so `parallel-lifecycle-20` is graded, but
`lifecycle_completion_time` skips (resolved `vms` = 5 ≠ 20).

## Certification-scale run (certifiable if it passes)

Local plan file:

```yaml
schema_version: "1"
name: tr-virt-019-cert
backend: <your-backend>
concurrency: 1
select:
  ids: [TR-VIRT-019]
overrides:
  TR-VIRT-019:
    workload: virt-parallel
    vms: 20
    increment: 0
    max_iterations: 1
    data_volume_count: 9
    vm_image: quay.io/containerdisks/fedora:41
```

(`vm_image` — use `quay.io/containerdisks/fedora:41` or your own image.)

Run:

```bash
bin/harness preflight --catalog catalog.json \
  --plan tr-virt-019-cert.yaml --backends backends.local.yaml
bin/harness run --catalog catalog.json --thresholds thresholds.json \
  --plan tr-virt-019-cert.yaml --backends backends.local.yaml \
  --workdir ./out --output ./out -v
```

## Cluster requirements

- ≥ 3 schedulable workers (migration)
- VolumeSnapshotClass on the backend class
- KubeVirt + CDI

Preflight probes `virtctl`, KubeVirt/CDI CRDs, and the storage class.

## Related

- TR: [TR-VIRT-019](../test-requirements/TR-VIRT-019.md)
- Workload: [virt-parallel](../workloads/virt-parallel.md)
- Smoke: [smoke run](tr-virt-019-parallel-vm-lifecycle-smoke.md)
