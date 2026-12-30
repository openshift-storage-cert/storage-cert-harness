---
type: index
title: Test Requirements
description: Index of certification test requirements — all 11 root-catalog entries.
tags: [test-requirement, certification]
timestamp: 2026-12-28T00:00:00Z
---

# Test Requirements

All 11 TRs in the root `catalog.json` (schema 2.0, KB commit `66a4b8f0`)
are Level 3 and `verified: accepted`. Gate values live only in
`thresholds.json` (catalog carries descriptors; see `decisions/0023`):

| ID | Title | Automation tool | Deep page |
|----|-------|-----------------|-----------|
| TR-STOR-002 | FIO Storage IO Performance | virtbench fio | — |
| [TR-STOR-006](TR-STOR-006.md) | PVC Density and Provisioning | kube-burner-ocp pvc-density | ✔ |
| TR-VIRT-001 | Cold VM Boot Storm Performance at Scale | virtbench datasource-clone --boot-storm | — |
| TR-VIRT-004 | Parallel VM Live Migration | kube-burner-ocp virt-migration | — |
| [TR-VIRT-007](TR-VIRT-007.md) | VM HA Restart After Node Failure | virtbench failure-recovery | ✔ |
| TR-VIRT-008 | Node Drain Performance | virtbench vm-ops drain-nodes | — |
| TR-VIRT-010 | VM Snapshot at Scale | kube-burner (volumeSnapshotLatency) | — |
| TR-VIRT-013 | Per-Node Scale Ceiling (VMs + Volumes/LUNs) | virtbench datasource-clone --single-node | — |
| TR-VIRT-018 | VM Cloning at Scale | virtbench datasource-clone --num-disks 2 | — |
| [TR-VIRT-019](TR-VIRT-019.md) | Parallel VM Lifecycle at Progressive Scale | kube-burner-ocp virt-parallel | ✔ |
| TR-VIRT-027 | Snapshot Depth Per Volume | kube-burner | — |

Two registered virtbench scenarios have no current catalog entry: TR-STOR-001
(disk-ops) and TR-VIRT-002 (datasource-clone).
