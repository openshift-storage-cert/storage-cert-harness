# 0023. In-memory object inventory per test execution

- **Status:** Accepted
- **Date:** 2026-11-29
- **Tracking:** ECOPROJECT-5642

## Context

Workloads create resources whose underlying objects may outlive their parents.
An end-of-test query can miss a deleted parent that connects a survivor to the
execution. Watch events for related resources can also arrive in any order.

## Decision

Each execution has a typed inventory pipeline. The generic ledger stores
lifecycle state by key, including confirmed deletions. Kubernetes identifies
observed objects by UID and retains separate, sanitized relationship evidence
for baseline exclusion, attribution, and discovery through deleted parents.
The Kubernetes watcher and Korrel8r brain use the same key type.

The four pipeline events are upsert, confirmed deletion, completed lookup,
and coverage gap. A successful check can clear a recoverable gap for
its scope. Lost watch history stays visible after a relist. Cleanup requires
no attributed survivors that must be deleted, no pending discovery or initial
lookups, and no unresolved coverage gaps.

A coordinator serializes updates and queries for each attempt and batches
changes for discovery once per second. The tracker and discovery worker run
network operations outside the coordinator. Shared setup provisions a
Korrel8r service for each live kubeconfig and removes it after tracking ends.

## Decision notes

An end-of-test list is simpler but can lose links through deleted parents.
The in-memory ledger preserves observed evidence and accepts data from a
kubeconfig-backed tracker or a future controller. Its memory use grows with
observed UIDs, and a process restart loses the records. Watch and lookup gaps
remain visible so callers can assess incomplete coverage.
