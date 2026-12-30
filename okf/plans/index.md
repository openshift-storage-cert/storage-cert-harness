---
type: index
title: Test Plans
description: Index of the harness YAML test plans shipped in plans/.
tags: [test-plan, yaml]
timestamp: 2026-12-28T00:00:00Z
---

# Test Plans

The plans that actually ship in `plans/`. Every plan except
`harness-smoke-plan.yaml` has a `make run-<plan-name>` shortcut:

| Plan | Selects | Notes |
|------|---------|-------|
| `harness-smoke-plan.yaml` | 9 non-disruptive TRs at smoke scale | internal smoke (used by `make run-harness-smoke`); excludes TR-VIRT-007/008 |
| `level3-customer-load-80.yaml` | TR-STOR-002 | customer data-path plan, load-80 profile |
| `level3-customer-no-load-80.yaml` | the 10 Level-3 TRs **except** TR-STOR-002 | customer plan for all non-FIO criteria; **includes disruptive TR-VIRT-007/TR-VIRT-008** |
| `level3-internal-minimal.yaml` | all 11 TRs at smoke scale | **includes disruptive TR-VIRT-007/TR-VIRT-008**; not certification scale; uses TR-VIRT-004 variants |
| `tr-virt-010-vm-snapshot-smoke.yaml` / `-scale.yaml` | TR-VIRT-010 | snapshot plans |
| `virtbench-fio-concurrent.yaml` / `virtbench-fio-live-smoke.yaml` | TR-STOR-002 | fio plans |

The bundle's historical `tr-stor-006-*` and `tr-virt-019-*` plan files were
removed from `plans/`; the deep pages below explain how to run those TRs
with the shipped plans or a local override file:

- [TR-STOR-006 plans](tr-stor-006-pvc-density.md) (full scale, smoke)
- [TR-STOR-006 negative testing](tr-stor-006-negative-plans.md) (fixture-based)
- [TR-VIRT-019 plans](tr-virt-019-parallel-vm-lifecycle.md) (smoke, bounded progressive)

Generic invocation:

```bash
bin/harness run --catalog catalog.json --thresholds thresholds.json \
  --plan plans/<name>.yaml --backends backends.example.yaml --backend <name>
```
