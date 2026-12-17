# Resource tracker relationships

The tracker watches the workload namespaces and checks explicitly requested objects by name. [Korrel8r](../../internal/inventory/korrel8r/README.md) discovers related objects beyond those watches. Each row describes a discovery rule. The resolver uses namespace membership, ownership evidence, and verified bindings to decide which UIDs cleanup waits for. [Inventory design](../../decisions/0023-execution-object-inventory.md)

| From | Discover | How to follow or verify the relationship |
| --- | --- | --- |
| Test execution | Namespace (cluster-scoped) | Look up the workload namespace by name. Verify its execution label and record its UID so a recreated namespace has a separate identity. |
| Namespace | Namespaced objects | Watch the selected kinds in that namespace. This covers VMs, VMIs, DataVolumes, PVCs, Pods, and supporting objects such as Secrets and RoleBindings. A child’s owner references can identify its specific parent by UID. |
| Pod | PVCs and node | Each `spec.volumes[].persistentVolumeClaim.claimName` identifies a claim in the Pod’s namespace. Pair each claim with `spec.nodeName` once scheduled. Mounting a shared claim establishes use only. |
| PVC | PV (cluster-scoped) | Once `spec.volumeName` is set, GET that PV. Verify `spec.claimRef` matches the PVC’s namespace and name, and its UID when provided. |
| CSI PV + scheduled Pod using its claim | VolumeAttachment (cluster-scoped) | For each observed node, compute the standard CSI attachment name from the PV’s volume handle, driver, and node name. GET the candidate and verify its `spec.source.persistentVolumeName`, `spec.attacher`, and `spec.nodeName` before recording its UID. |
| Source PVC used by a snapshot clone | Temporary VolumeSnapshot | Virtbench preflight resolves the source PVC’s namespace. Watch snapshots there and identify the one created by this execution’s label and `spec.source.persistentVolumeClaimName`. |
| VolumeSnapshot | VolumeSnapshotContent (cluster-scoped) | GET `status.boundVolumeSnapshotContentName`. Verify the content’s `spec.volumeSnapshotRef` matches the snapshot’s namespace and name, and its UID when provided. |
| Temporary StorageClass created by the harness | CDI StorageProfile (both cluster-scoped) | The create response identifies the generated class. GET the same-named profile and verify its owner reference against the class UID. The backend’s pre-existing class stays outside cleanup. |

For a Pod with two disks, each claim has its own PVC → PV branch. Re-evaluate a branch when its claim binds or a consuming Pod gets scheduled, whichever arrives last. Keep previously observed nodes through migration and verified UIDs through parent deletion. A named lookup can miss an attachment that disappears before the lookup succeeds.

## Reconciliation and cleanup

The plan indexes attempts by execution ID and rejects duplicate IDs. Attempts using the same kubeconfig share a tracker client and a Korrel8r service. Each attempt starts its own tracking session with a fresh baseline, coordinator, channel and ledger. A late deletion updates the attempt that tracked the resource. A watch gap stays with the session that experienced it.

Each coordinator has a bounded Go channel. The Kubernetes translator sends each observation through that channel. The ledger holds the latest sanitized fields alongside the generic resource metadata, including after deletion. The resolver preserves verified relationships and decides which objects belong to the attempt. Inventory queries use the same channel so readers see all updates processed before their query.

Once per second the coordinator reconciles changes recorded since the last tick. It skips idle ticks. A burst of updates to one UID uses the latest record, including a deletion. Scheduling resolves the execution inventory once per batch and revisits Pods affected by PVC or PV changes. Cleanup includes any pending batch in its completion check.

The discovery strategy schedules work on a separate worker. For each queued identity the worker reads the latest ledger record via `ResourceReader` and passes its sanitized fields to the plan’s Korrel8r service. Queries run outside the coordinator loop. A deleted Pod, PVC, and PV can still lead to a surviving attachment if the ledger captured each intermediate binding and the PV’s CSI fields. The resolver accepts each verified branch independently. If one claim is missing, the tracker can still follow the other disk while discovery retries the missing branch.

The tracker checks newly requested names promptly and refreshes known targets every second. Cleanup waits for the initial check of each new target. A missing candidate satisfies that check. Repeating a request for the same target does not restart the initial wait.

`Done` describes the current inventory and outstanding discovery work. Later events can still arrive. A failed read or unresolved reference produces a coverage gap. By default the harness waits up to 30 minutes after teardown, records survivors and gaps including pending lookups at timeout, and continues. Plans may override `cleanup.timeout` and `cleanup.on_timeout`.
