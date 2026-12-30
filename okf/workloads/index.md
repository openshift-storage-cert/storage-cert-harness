---
type: index
title: Workloads
description: Index of kube-burner-ocp workload subcommands referenced by harness plans.
tags: [workload, kube-burner-ocp]
timestamp: 2026-12-28T00:00:00Z
---

# Workloads

| Name | Subcommand | Used by TR |
|------|------------|------------|
| [pvc-density](pvc-density.md) | `pvc-density` | [TR-STOR-006](../test-requirements/TR-STOR-006.md) |
| [virt-migration](virt-migration.md) | `virt-migration` | TR-VIRT-004 |
| [virt-parallel](virt-parallel.md) | `virt-parallel` | [TR-VIRT-019](../test-requirements/TR-VIRT-019.md) |

One adapter (`internal/tools/kubeburnerocp`) serves all three; the plan
`workload` param selects the subcommand. The generic `kube-burner` tool and
the eight virtbench scenarios are separate integrations outside this
bundle's deep scope (see [adapters](../adapters/index.md)).
