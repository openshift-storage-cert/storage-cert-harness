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

Use a read-only Kubernetes confirmation around teardown. A pre-teardown timeout
is a log warning. The final cleanup result uses post-teardown verification,
known survivors, and unresolved coverage or discovery.

## Decision notes

### Options considered

- A watch with a read-only confirmation preserves intermediate observations and
  checks for watch lag at teardown.
- Polling alone can miss a relationship that exists between reads.
- A parallel snapshot writer requires coordination with watch updates.

### Consequences

The tracker needs a cursor for each scope it watches. The ledger retains
sanitized evidence for the lifetime of an execution. Read failures and expired
watch history can limit cleanup verification.
