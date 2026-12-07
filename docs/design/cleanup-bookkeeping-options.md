# Cleanup bookkeeping design options

This draft captures earlier API and lifecycle options. The current design uses a tracker, execution-scoped ledgers, and a resolver. Each attempt has its own execution ID.

## Tracker API

The tracker uses a kubeconfig to watch workload namespaces and discover related objects. It sends observations and relationships to the ledger, then continues checking discovered objects until the plan ends.

```go
type Tracker interface {
    // BeginExecution starts tracking the expected namespaces for an attempt.
    BeginExecution(ctx context.Context, executionID string, namespaces []string) error
    // Close stops the tracker and its watches.
    Close() error
}
```

The tracker watches namespaced objects and uses named lookups to discover and recheck cluster-scoped objects. For example, it follows a PVC to its PV and uses Pod and PV information to find a VolumeAttachment. The resolver interprets selected object fields and requests related lookups from the tracker.

## Ledger API

The ledger receives observations and relationships. It keeps object identities and current deletion state, resolves ownership for each execution, and reports lookup or watch gaps. It has no Kubernetes client.

```go
type Ledger interface {
    // BeginExecution registers an attempt and its current baseline.
    BeginExecution(ctx context.Context, executionID string) error
    // Observe records an object event and its relationships.
    Observe(ctx context.Context, observation Observation) error
    // ObserveMissing reports that a named lookup found no object.
    ObserveMissing(ctx context.Context, object corev1.ObjectReference) error
    // Inventory returns the known objects and gaps for an attempt.
    Inventory(ctx context.Context, executionID string) (Inventory, error)
    // Done reports whether the attempt currently has survivors.
    Done(ctx context.Context, executionID string) (CompletionStatus, error)
    // Close stops the ledger and its request worker.
    Close() error
}
```

`Inventory` contains the execution's observed history, survivors, and gaps. `Done` reports the current ledger state. Later observations can change the answer. The cleanup caller applies the timeout policy and reports coverage gaps.

Objects are identified by UID. Relationships use the references provided by Kubernetes. An object can be part of one execution's history and part of a later execution's baseline.

### Observations and relationships

The following structs illustrate the proposed input contract. The tracker constructs them from Kubernetes objects and watch events.

```go
type Observation struct {
    Event         watch.EventType
    Object        metav1.PartialObjectMetadata
    ExecutionID   string
    Relationships []Relationship
}

type Relationship struct {
    Target      corev1.ObjectReference
    Match       MatchMode
    Consumption bool
}

type MatchMode uint8

const (
    MatchByUID MatchMode = iota
    MatchByUniqueName
)
```

An observation describes an added, modified, or deleted object. Its metadata includes the object's kind, name, namespace, UID, resource version, and owner references. The execution ID is included when the object carries an execution label.

A relationship connects the observed object to a target. The match mode states whether the target is identified by UID or by name. `Consumption` records a use relationship, such as a Pod using a PVC.

For example, the tracker can send an observation for PV `pv-1` with a relationship to PVC UID `pvc-1`. The ledger can use that link to attribute the PV to the execution that owns the PVC. The tracker keeps discovery-only facts, such as the PV's CSI driver and volume handle.

## Options

| Option | Shape | Benefits | Tradeoffs |
| --- | --- | --- | --- |
| One tracker, multiple ledgers | Tracker routes observations directly to each execution ledger | Small number of components; each ledger owns its execution | Tracker owns routing and ledger lifecycles; shared objects may be stored more than once |
| One tracker, ledger manager | Tracker sends observations to a manager that routes them to execution ledgers | Ledger lookup and lifecycle are centralized; tracker has one bookkeeping destination | Additional component and routing contract; shared objects may be stored more than once |
| One tracker, one plan ledger | Tracker sends observations to one ledger; queries include an execution ID | One destination and one object record per UID; late deletions remain visible across attempts | Ledger must maintain execution-specific baselines and attribution |

The current harness reuses a Kubernetes client and keeps each execution’s tracker and ledger active until the plan ends.

When an execution times out and policy allows the next test to start, its unresolved objects remain tracked until they disappear or the plan ends. The ledger reports their later deletion for the original execution.

## Scope for discussion

- Shared source-namespace tracking is deferred.
- The execution label remains ownership evidence for workload namespaces.
- A fresh-list confirmation before cleanup completion is not part of this proposal.
- Channel cancellation, shutdown, and error reporting need an explicit contract.
