# 0012. TR-VIRT-010 VM snapshot test with kube-burner

- **Status:** Accepted
- **Date:** 2026-08-31

## Context

TR-VIRT-010 measures `VirtualMachineSnapshot` creation to `readyToUse`.
virtbench lacks this measurement; kube-burner-ocp lacks a standalone VM-snapshot
workload.

## Decision

Register `internal/tools/kubeburner` as `kube-burner` for TR-VIRT-010, using the
released image's `kube-burner init -c <config>` with embedded configuration and
VM/snapshot templates.

- Create VMs and wait for them to run, then create snapshots and wait for
  readiness. Collect kube-burner's snapshot latency measurements.
- `replicas` is the VM count; optional `snapshot_count` is the total snapshot
  count and defaults to `replicas`. For more snapshots than VMs, render sequential
  jobs, each creating at most one snapshot per VM and waiting before the next job.
- Take the StorageClass from the selected backend. The threshold bundle supplies
  `snapshot_ready_time@p99`; thresholds may be committed in the clear under
  ADR-0017. Parse milliseconds and use shared unit-normalized grading.

## Decision notes

### Options considered

- **Generic kube-burner adapter (chosen):** supplies the missing snapshot
  workload through embedded assets; adds a separate adapter to maintain.
- **Existing virtbench / kube-burner-ocp workloads:** lack the required standalone
  measurement. Consolidation can follow if execution paths converge.

### Consequences

Include cluster-free parser fixtures alongside embedded runtime assets.

The test requires OpenShift Virtualization, CDI, a compatible StorageClass, and
a VolumeSnapshotClass. The production KB mapping and threshold are maintained
in the KB export.

Related: [ADR-0003](0003-harness-architecture-ports-and-adapters.md),
[ADR-0017](0017-thresholds-are-publicly-accessible.md),
[ADR-0006](0006-adopt-kb-export-v2-contract.md),
[ADR-0008](0008-scenario-table-and-unit-normalization.md).

> **Accepted 2026-12-28:** shipped in harness v0.1.111 — `internal/tools/kubeburner` provides TR-VIRT-010 and TR-VIRT-027 with golden-tested parsing. Status
> aligned with practice during the 2026-12 documentation revival; the decision
> text is unchanged.

## Implementation note (2026-12-28)

The integration provides **TR-VIRT-010 and TR-VIRT-027** ("snapshot depth per
volume"): `internal/tools/kubeburner` registers both, and
`internal/tools/kubeburner/params.go` distinguishes total snapshot count from
one-volume depth (TR-VIRT-027 requires `replicas=1`). Execution uses the host
`kube-burner` binary from `PATH`, not a released image Job (see
[ADR-0024](0024-tools-execute-as-host-binaries.md)). StorageClass handling
grew beyond "take the class from the selected backend": preflight resolves a
snapshot-compatible class (explicit config → profile selection → unique driver
default), and provisioning may generate a StorageClass and patch its
snapshot-class profile (`internal/clustercheck/snapshot.go`,
`internal/tools/kubeburner/storage.go`).
