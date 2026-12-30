---
type: index
title: Adapters
description: Index of harness automation-tool adapter concepts.
tags: [automation-tool, adapter]
timestamp: 2026-12-28T00:00:00Z
---

# Adapters


All registered integrations (`cmd/harness/main.go` blank-imports them; tools
execute as host binaries — see `decisions/0024`):

| Tool (registry name) | Provides TRs | Package |
|------|--------------|---------|
| [kube-burner-ocp](kube-burner-ocp.md) | TR-STOR-006, TR-VIRT-004, TR-VIRT-019 | `internal/tools/kubeburnerocp` |
| kube-burner | TR-VIRT-010, TR-VIRT-027 | `internal/tools/kubeburner` |
| virtbench `datasource-clone` | TR-VIRT-002 *(registered; no current catalog entry)* | `internal/tools/virtbench` |
| virtbench `datasource-clone --boot-storm` | TR-VIRT-001 | `internal/tools/virtbench` |
| virtbench `datasource-clone --num-disks 2` | TR-VIRT-018 | `internal/tools/virtbench` |
| virtbench `datasource-clone --single-node` | TR-VIRT-013 | `internal/tools/virtbench` |
| virtbench `vm-ops drain-nodes` | TR-VIRT-008 | `internal/tools/virtbench` |
| virtbench `fio` | TR-STOR-002 | `internal/tools/virtbench` |
| virtbench `failure-recovery` | TR-VIRT-007 | `internal/tools/virtbench` |
| virtbench `disk-ops` | TR-STOR-001 *(registered; no current catalog entry)* | `internal/tools/virtbench` |
| example (reference integration) | EX-* | `internal/tools/example` |

Catalog `automation_tool` values may carry a workload qualifier (e.g.
`kube-burner-ocp pvc-density`); the harness resolves an exact registry-name
match first, then the integration whose `Provides` contains the TR id.

This bundle documents the [kube-burner-ocp](kube-burner-ocp.md) adapter in
depth; the others are covered by their source packages and
`docs/adapter-authoring.md`.
