---
type: pipeline
title: kube-burner-ocp adapter stages
description: >-
  End-to-end stage flow for kube-burner-ocp workloads via host execution.
tags: [pipeline, preflight, provision, run, collect, parse]
timestamp: 2026-12-28T00:00:00Z
---

# kube-burner-ocp Pipeline Stages

## Overview

```text
Preflight → Provision → Run → Collect → Parse → (Grader) → Report
                ↑                              ↓
            results_dir                  LogBundle.Data + RefsByTR
```

Tool: [kube-burner-ocp](../adapters/kube-burner-ocp.md). Workloads:
[pvc-density](../workloads/pvc-density.md),
[virt-migration](../workloads/virt-migration.md),
[virt-parallel](../workloads/virt-parallel.md).

## 1. Preflight (`preflight.Check`)

- `commonChecks` — `kube-burner-ocp` binary availability and, when a backend
  is configured, its storage class; each check is cached per run via
  `RunCtx.CheckOnce`
- Per TR: `resolveParams` + `validate()` — a param failure emits an error
  finding with `BlocksTRs: [<that TR>]`, so only the affected TR is blocked
  (decisions/0022); workload prerequisites (`virtctl` host binary for
  virt-migration/virt-parallel; KubeVirt/CDI CRD probes) are checked per TR
  the same way
- TR-specific checks dispatch from a `trCheckFuncs` table
- Resolved params are stored in the bag

## 2. Provision (`provisioner.Provision`)

- Creates `{WorkDir}/kubeburner-results/` and sets bag `results_dir`

## 3. Run (`runner.Run`)

For each TR:

1. A **unique per-attempt subdirectory** `os.MkdirTemp(resultsDir, "<TR-ID>-")`
   (previous invocations are kept for diagnostics but never collected)
2. `buildCLIArgs(params, storageClass)` renders the subcommand + typed flags
   (e.g. `virt-parallel --initial-vms 3 …`)
3. The host `kube-burner-ocp` binary executes with the host kubeconfig
4. A `kboRun` records Iterations, TRID, Workload, Subdir, RunErr, Skipped

Duplicate workload in the job → `Skipped`, no command (shared namespace).

## 4. Collect (`collector.Collect`)

- Reads `kbo_runs` from the bag; skipped runs are omitted
- Walks each run's subdirectory for `jobSummary.json`, `*Quantiles*`,
  `vmiLatencyMeasurement-*`, `vmimLatencyMeasurement-*`
- Data keys are `{TR-ID}/{relative path}`; per-TR file attribution is kept in
  `LogBundle.RefsByTR` so a multi-TR job cannot mix evidence

## 5. Parse (`parser.Parse`)

- Per `kboRun`: prefix-filter the log data, call
  `ParseResults(workload, trID, data)`
- Missing summary → fail verdict carrying the run error
- Output: `[]core.TestResult` → grader; see
  [parsed metrics](../output-schema/harness-parsed-metrics.md)

## 6. Teardown (`teardown.Teardown`)

No-op — the workload handles garbage collection via kube-burner job cleanup.

## Scheduling constraints

From `ToolIntegration`: `ParallelSafe: false`, exclusivity groups
`kube-burner`, `cdi`, `storage`; plans set `concurrency: 1`. Cluster access
(kubeconfig, `kubectl`/`oc` on PATH) is required for live runs;
`virtctl` is additionally required by virt-migration and virt-parallel.

## Example commands

```bash
# Offline KB validation
bin/harness validate --catalog catalog.json --thresholds thresholds.json

# Shipped plan shortcuts (see plans/index.md)
make run-level3-internal-minimal KUBECONFIG=~/kubeconfig
make run-tr-virt-010-vm-snapshot-smoke KUBECONFIG=~/kubeconfig
```

Parser unit tests use `testdata/` via `go test` — no cluster required.

## Output

See [output-schema](../output-schema/index.md) for raw JSON artifacts,
[parsed metrics](../output-schema/harness-parsed-metrics.md), and the run
report set (`report.json/md/junit.xml/junit.flat.xml/html`).

## Plans

- [plans index](../plans/index.md) — shipped plans and make shortcuts
- [TR-STOR-006 plans](../plans/tr-stor-006-pvc-density.md) (full scale / smoke / negative)
- [TR-VIRT-019 plans](../plans/tr-virt-019-parallel-vm-lifecycle.md) (smoke / bounded progressive)
