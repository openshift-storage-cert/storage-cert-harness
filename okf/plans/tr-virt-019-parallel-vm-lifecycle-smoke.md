---
type: test-plan
title: TR-VIRT-019 smoke run
description: >-
  TR-VIRT-019 wiring smoke — lives in the shipped harness-smoke-plan.yaml; a
  clean run is not certifiable at smoke scale.
tags: [plan, TR-VIRT-019, virt-parallel, smoke]
timestamp: 2026-12-28T00:00:00Z
---

# TR-VIRT-019 Smoke Run

The TR-VIRT-019 smoke lives in the shipped `plans/harness-smoke-plan.yaml`
(used by `make run-harness-smoke`); no dedicated smoke plan ships. Its
TR-VIRT-019 override:

```yaml
TR-VIRT-019:
  workload: virt-parallel
  vms: 3
  initial_vms: 3
  increment: 0
  data_volume_count: 1
  max_iterations: 1
  namespace: harness-smoke-virt-019
  timeout: 20m
  skip_migration_job: false
```

Expected outcome at smoke scale: a clean run grades the lifecycle evidence
at 3 VMs but **skips** `parallel-lifecycle-20` and the `vms=20` timing bar —
the run is not certifiable. Migration stays enabled
(`skip_migration_job: false`); every `skip_*_job` must be absent or `false`.

CI's smoke job grades against `ci/config/smoke/thresholds-smoke.json`, which
adds a smoke-scope bar (`lifecycle_completion_time ≤ 25 min` at `vms: 3`);
the generic invocation below uses the root `thresholds.json`.

Run via the shipped smoke plan:

```bash
make run-harness-smoke KUBECONFIG=~/kubeconfig
```

or the generic invocation:

```bash
bin/harness run --catalog catalog.json --thresholds thresholds.json \
  --plan plans/harness-smoke-plan.yaml --backends backends.local.yaml \
  --workdir ./out --output ./out -v
```

## Related

- TR: [TR-VIRT-019](../test-requirements/TR-VIRT-019.md)
- Workload: [virt-parallel](../workloads/virt-parallel.md)
- Certification scale: [bounded progressive + certification scale](tr-virt-019-parallel-vm-lifecycle.md)
