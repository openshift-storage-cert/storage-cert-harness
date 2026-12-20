// Package k8s records Kubernetes observations for an execution.
package k8s

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/runtime"
)

// ResourceReader returns detached records, including deleted resources.
type ResourceReader interface {
	GetByID(source, uid string) (Record, bool)
	FindByName(kind ResourceKind, namespace, name string) []Record
}

type Record struct {
	Observation
	FirstSeen, LastSeen    time.Time
	DeleteObserved         bool // A delete event or confirmed absence of this UID, including replacement.
	PresentBeforeExecution bool
	NamespaceUID           string
	Evidence               string
	Consumes               []core.Resource
}

// SourceData copies the sanitized fields only when discovery needs them.
func (r Record) SourceData() runtime.Object {
	if r.payload == nil {
		return nil
	}
	return r.payload.DeepCopyObject()
}

// Resource returns the shared resource representation of this record.
func (r Record) Resource() core.Resource {
	resource := r.ResourceMetadata.Resource
	resource.LastSeen = r.LastSeen.UTC().Format(time.RFC3339)
	return resource
}

// GetByID returns a record using its source and identifier.
func (l *Ledger) GetByID(source, uid string) (Record, bool) {
	r, ok := l.objects[resourceID{source, uid}]
	if !ok {
		return Record{}, false
	}
	item, _ := l.items.Get(k8sKey(r.ResourceMetadata.Resource))
	r.DeleteObserved = item.State == core.StateDeleted
	r.DeletionTimestamp = item.DeletionTimestamp
	r.Finalizers = item.Diagnostics
	r.ResourceMetadata = r.clone()
	r.Relationships = slices.Clone(r.Relationships)
	r.Consumes = slices.Clone(r.Consumes)
	return r, true
}

// FindByName returns all recorded identities for a resource name.
func (l *Ledger) FindByName(kind ResourceKind, namespace, name string) []Record {
	ids := l.byName[ledgerObjectKey(kind, namespace, name)]
	records := make([]Record, 0, len(ids))
	for _, uid := range ids {
		if r, ok := l.GetByID(uid.source, uid.uid); ok {
			records = append(records, r)
		}
	}
	return records
}

// List returns detached copies of all records.
func (l *Ledger) List() []Record {
	records := make([]Record, 0, len(l.objects))
	for id := range l.objects {
		r, _ := l.GetByID(id.source, id.uid)
		records = append(records, r)
	}
	return records
}

// Ledger has a single writer. Read snapshots on the same observation loop.
type Ledger struct {
	executionID string
	objects     map[resourceID]Record
	items       *core.MemoryLedger[K8sKey]
	pipeline    *core.Orchestrator[K8sKey]
	byName      map[ledgerKey][]resourceID
	gaps        map[ResourceKind]string
}

func New(executionID string) *Ledger {
	items := core.NewMemoryLedger[K8sKey]()
	return &Ledger{
		executionID: executionID, objects: make(map[resourceID]Record),
		items: items, pipeline: core.NewOrchestrator[K8sKey](nil, nil, items),
		byName: make(map[ledgerKey][]resourceID), gaps: make(map[ResourceKind]string),
	}
}

// ExecutionID identifies the execution associated with this ledger.
func (l *Ledger) ExecutionID() string {
	return l.executionID
}

// CoverageGaps returns collections with gaps in their observation history.
func (l *Ledger) CoverageGaps() map[ResourceKind]string {
	gaps := make(map[ResourceKind]string, len(l.gaps))
	for kind, reason := range l.gaps {
		gaps[kind] = reason
	}
	return gaps
}

// RecordGap stores a coverage gap and the attribution evidence supplied by the resolver.
func (l *Ledger) RecordGap(resource ResourceKind, reason string, attributed []Record) {
	if _, exists := l.gaps[resource]; exists {
		return
	}
	for _, record := range attributed {
		e, exists := l.objects[resourceID{record.Source, record.UID}]
		if !exists {
			continue
		}
		e.NamespaceUID = record.NamespaceUID
		e.Evidence = record.Evidence
		l.objects[resourceID{record.Source, record.UID}] = e
	}
	l.gaps[resource] = reason
}

// Seed records a UID from the pre-execution list.
func (l *Ledger) Seed(facts Observation, at time.Time) error {
	return l.record(objectEvent(core.EventUpsert, facts), facts, at, true)
}

// Observe records a lifecycle event with its Kubernetes evidence.
func (l *Ledger) Observe(kind core.EventType, facts Observation, at time.Time) error {
	if kind != core.EventUpsert && kind != core.EventDelete {
		return fmt.Errorf("invalid object event %d", kind)
	}
	return l.record(objectEvent(kind, facts), facts, at, false)
}

func objectEvent(kind core.EventType, facts Observation) core.Event[K8sKey] {
	item := toItem(facts)
	if kind == core.EventDelete {
		item.State = core.StateDeleted
	}
	return core.Event[K8sKey]{Type: kind, Key: item.Key, Item: item}
}

// ObserveMissingResource marks one source's resource as deleted.
func (l *Ledger) ObserveMissingResource(source, uid string, at time.Time) error {
	record, ok := l.GetByID(source, uid)
	if !ok || record.DeleteObserved {
		return nil
	}
	return l.Observe(core.EventDelete, record.Observation, at)
}

func (l *Ledger) record(event core.Event[K8sKey], o Observation, at time.Time, presentBeforeExecution bool) error {
	if o.UID == "" || o.Name == "" {
		return fmt.Errorf("object has no identity")
	}
	id := resourceID{o.Source, o.UID}
	e, exists := l.objects[id]
	if !exists {
		e.FirstSeen = at
		k := ledgerObjectKey(ResourceKind{Source: o.Source, APIVersion: o.APIVersion, Kind: o.Kind}, o.Namespace, o.Name)
		l.byName[k] = append(l.byName[k], id)
	}
	if exists && ((e.Source != o.Source || e.APIVersion != o.APIVersion || e.Kind != o.Kind) || e.Name != o.Name || e.Namespace != o.Namespace) {
		return fmt.Errorf("identity changed for UID %s", o.UID)
	}
	prior, _ := l.items.Get(event.Key)
	if prior.State == core.StateDeleted && event.Type != core.EventDelete {
		return nil
	}
	o.ResourceMetadata = o.clone()
	o.Relationships = slices.Clone(o.Relationships)
	if o.payload != nil {
		o.payload = o.payload.DeepCopyObject()
	} else {
		o.payload = e.payload
	}
	l.pipeline.Apply(event)
	o.DeletionTimestamp = nil
	o.Finalizers = nil
	e.Observation = o
	e.LastSeen = at
	e.PresentBeforeExecution = e.PresentBeforeExecution || presentBeforeExecution
	l.objects[id] = e
	return nil
}

type Inventory struct {
	History   []Record
	Survivors []Record
	Gaps      []string
}

type CompletionStatus struct {
	Done      bool
	Inventory Inventory
}

type resourceID struct{ source, uid string }

type ResourceKind struct{ Source, APIVersion, Kind string }
type ledgerKey struct{ source, group, kind, namespace, name string }

func ledgerObjectKey(kind ResourceKind, namespace, name string) ledgerKey {
	group, _, hasGroup := strings.Cut(kind.APIVersion, "/")
	if !hasGroup {
		group = ""
	}
	return ledgerKey{kind.Source, group, kind.Kind, namespace, name}
}
