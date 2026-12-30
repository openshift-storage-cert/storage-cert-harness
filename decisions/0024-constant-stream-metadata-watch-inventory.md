# 0024. Constant-stream, metadata-first watch inventory

- **Status:** Proposed
- **Date:** 2026-12-28

## Context

The teardown inventory tracker watched one stream per `(kind, namespace)` scope plus one per discovered named object: ~18·N streams and ~19·N rate-limited startup requests, at a default workload scale of N=100 namespaces (virtbench scale TRs; plan-overridable to 1000). Measured on the fake-apiserver baseline scenario at the production client rate limit (QPS 5):

- The readiness gate opened in 38s against a ~13%-synced inventory, because per-request timeouts (10s GET / 30s LIST) expire inside the rate-limiter queue and gaps satisfy startup readiness; full sync took 343s of retry storms.
- 1,592 gap records remained at completion for a healthy run — with the "unverified when gaps exist" status precedence, every 100-VM attempt graded unverified on rate-limiter noise alone.
- ~3,700 requests, 1,800 streams, 118MB heap per attempt; at N=1000 the same shape means ~20,000 streams and startup that cannot converge (the queue-depth a 30s LIST timeout tolerates is ~30×QPS).

Verified on the lab cluster (OCP 4.22 / k8s 1.35): `sendInitialEvents` (WatchList) streams the initial state in one request; `PartialObjectMetadata` negotiation works for core kinds and CRDs; a metadata event is ~7KB on the wire (managedFields dominate — scrub at ingest) versus ~23KB full-object; apiserver defaults give 30-60 minute randomized watch lifetimes and 250 HTTP/2 streams per connection.

This reverses two working-note positions from the teardown handoff: "prefer scoped namespace watches" and "no all-cluster PV/VA watch". Both predate the measured scale numbers and the metadata negotiation, which removes their basis (data volume) while keeping the semantic guarantee (complete, label-agnostic coverage of workload namespaces).

## Decision

One cluster-wide stream per resource kind, constant in N:

- **23 streams worst case**: 18 metadata-mode kinds (15 namespaced kinds, Namespace, StorageClass, StorageProfile) and 5 full-object kinds whose spec/status carry attribution foreign keys (PVC, VolumeSnapshot, PV, VolumeAttachment, VolumeSnapshotContent). Cluster-scoped FK kinds admit every event so a VolumeAttachment cannot race its PV's registration; the ledger's ownership filter keeps unowned records out of verdicts.
- **Startup** is one `sendInitialEvents` watch per kind, items staged until the `k8s.io/initial-events-end` bookmark, flushed per tracked scope only after the stream completes; any failure falls back to one unpaginated `rv=""` LIST (watch-cache served on 1.31+) plus a watch from its resourceVersion. A response with a `continue` token is treated as incomplete and discarded.
- **The readiness gate only opens on successful sync**: LookupDone clears startup readiness; gaps keep lookups pending but never satisfy the gate, and startup failures retry silently. This supersedes the old "initial LIST failure is a gap" contract, which masked broken startups (1,592-record noise above).
- **Per-kind cursor** advances on every frame — including untracked namespaces and bookmarks — before edge filtering, so idle workload namespaces never freeze the cursor into a false 410.
- **Ingest scrubbing**: `managedFields=nil`; only allowlisted labels (execution id, tool label, skip-cleanup-wait) and the cleanup-wait-reason annotation survive; metadata kinds never carry relationship payloads. Secret bodies are never materialized.
- **Pod spec** (nodeName, claimName) is fetched lazily by the discovery brain, deduplicated by UID (status churn never triggers refetches); a pod already deleted when first examined is terminal — it has no claims to establish, and blocking on it never converges.
- **Mid-run watch failures** emit per-scope gap evidence with history-lost semantics and force a full relist; long randomized client watch timeouts (30-55 min) replace the 90s re-watch churn.
- **Ledger indexes** (namespace roots, per-scope, per-namespace, owned, pending, gapped, discovery-failed) make attribution, relist reconciliation, and wait checks O(1) in the record count; the event channel holds 4096 slots so stream readers never backpressure into apiserver slow-watch termination.
- Client budget QPS 50 / burst 100; tracked namespaces are immutable per tracker (fresh tracker per attempt); a namespace added mid-run forces a full relist of its kind.

Invariants preserved: label-agnostic complete coverage of workload namespaces; absent-from-relist ⇒ deleted only after a fully successful relist; UID-keyed records survive replacement inside gaps; baseline objects are excluded from attribution; gaps surface in the report as first-class evidence.

Measured acceptance (same scenario, production QPS, N=100): gate 38.2s→0.07s, requests 3,741→122, streams 1,800→18, gap records 1,592→0, end-to-end 390s→8.3s, heap 118MB→17MB.

## Decision notes

### Options considered

- Per-namespace watchers (previous design) — measured above; fails at default scale.
- Per-namespace or per-kind polling — O(state) wire per sweep, sub-interval lifecycles vanish (a transient PVC can leave a `Retain` PV unattributed), per-ns sweeps are O(N) requests.
- Label-selector watches — coverage becomes trust-the-labels (operator-created and pre-existing objects carry none), and label flips emit synthetic DELETED events.
- SharedInformer/metadatainformer — silently swallows 410-gap evidence the report depends on.
- Cluster-scoped Secret mode for partner clusters that reject cluster-wide secret watch (per-namespace metadata watches) — kept as a config fallback; the default is cluster-wide. PartialObjectMetadata is content negotiation, not authorization: the grant still permits body reads with a different Accept header, and the ADR records that distinction.

### Consequences

- RBAC ask grows to cluster-wide `watch`/`list` on the tracked kinds, including secrets; secret data never transits (metadata negotiation), but partner-cluster reviews must accept the credential capability.
- Wire cost is 2-3× better per event, not 50×: managedFields ride every event until scrubbed client-side; system-namespace events cross the wire for tracked kinds and are dropped at the reader edge.
- Startup no longer degrades: an unavailable API blocks the attempt with a clear error instead of starting blind.
- The P0 baseline scenario (`TestInventoryScaleBaseline`) and ledger benchmarks are the falsifiable contract; the ADR numbers come from them and must be re-measured if this design changes.
