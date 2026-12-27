# 0023. Execution object inventory

- **Status:** Proposed
- **Date:** 2026-12-27

## Context

A live test can leave storage resources after its workload namespace is gone.
The harness needs to attribute resources to an execution and track deletion
alongside the workload verdict. A parent object can disappear while its
relationship evidence is still needed.

## Decision

Use Kubernetes watches for declared namespace collections and explicitly
registered names. Keep one resume cursor per watch. Initial lists and relists
use the same ordered observation path as watch events. An expired cursor leaves
a coverage gap. Collection watches are unfiltered by label. The ledger applies
ownership after observation.

Keep one execution ledger record per resource identity, including the UID.
Confirmed deletion is terminal for that UID. Keep the last useful relationship
evidence so discovery can link a deleted parent to a surviving resource. Treat
baseline resources separately from execution-owned resources. The active
namespace provides ownership evidence for its workload children. Execution
namespaces are unique within a plan.

Cleanup waits for tracked lookups and discovery to settle and for known blocking
resources to disappear. The result uses the observations available at that
point. A change still in transit on a watch can be missing from the result.

Discovery uses a named GET for standard CSI VolumeAttachments. It adds a
paginated cluster LIST when a volume can attach across nodes or a required
attachment is missing by name. One PV-name index serves each discovery pass.
The discovery service account needs cluster GET and LIST access to
`storage.k8s.io/volumeattachments`. A denied LIST leaves a discovery gap.

## Decision notes

### Options considered

- Watches preserve intermediate observations and use one ordered input per
  scope.
- Polling alone can miss a relationship that exists between reads.
- An extra confirmation read can detect watch lag but adds API traffic and a
  second wait at teardown.

### Consequences

The tracker needs a cursor for each scope it watches. The ledger retains
sanitized evidence for the lifetime of an execution. Read failures and expired
watch history can limit cleanup verification.
