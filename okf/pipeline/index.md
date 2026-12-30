---
type: index
title: Pipeline
description: Index of harness adapter pipeline stage documentation.
tags: [pipeline, stages]
timestamp: 2026-12-28T00:00:00Z
---

# Pipeline

| Concept | Description |
|---------|-------------|
| [kube-burner-ocp stages](kube-burner-ocp-stages.md) | Preflight → Provision → Run → Collect → Parse → Teardown, shared by all three workloads |

The orchestrator drives the stages per the
[kube-burner-ocp adapter](../adapters/kube-burner-ocp.md) for
[pvc-density](../workloads/pvc-density.md),
[virt-migration](../workloads/virt-migration.md) and
[virt-parallel](../workloads/virt-parallel.md). After parsing, verdicts are
graded and rendered into `report.json`, `report.md`, `report.junit.xml`,
`report.junit.flat.xml` and `report.html`.
