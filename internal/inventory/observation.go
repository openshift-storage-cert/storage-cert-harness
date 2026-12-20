package k8s

import (
	"maps"
	"slices"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/runtime"
)

type MatchMode uint8

const (
	MatchByUID MatchMode = iota
	MatchByUniqueName
)

type Relationship struct {
	Kind        string
	Target      core.Resource
	Match       MatchMode
	Consumption bool
}
type OwnerReference struct{ APIVersion, Kind, Name, UID string }
type ResourceMetadata struct {
	core.Resource
	ResourceVersion   string
	DeletionTimestamp *time.Time
	Finalizers        []string
	Labels            map[string]string
	OwnerReferences   []OwnerReference
}

func (m ResourceMetadata) clone() ResourceMetadata {
	m.Finalizers = slices.Clone(m.Finalizers)
	m.Labels = maps.Clone(m.Labels)
	m.OwnerReferences = slices.Clone(m.OwnerReferences)
	if m.DeletionTimestamp != nil {
		v := *m.DeletionTimestamp
		m.DeletionTimestamp = &v
	}
	return m
}

type Observation struct {
	payload runtime.Object
	ResourceMetadata
	ExecutionID       string
	SkipCleanupWait   bool
	CleanupWaitReason string
	Relationships     []Relationship
}

func (o *Observation) addRelationship(link Relationship) {
	if !slices.Contains(o.Relationships, link) {
		o.Relationships = append(o.Relationships, link)
	}
}

func (o Observation) Resource() core.Resource { return o.ResourceMetadata.Resource }

// WithSourceData attaches the source translator's sanitized fields.
func (o Observation) WithSourceData(data runtime.Object) Observation {
	o.payload = data
	return o
}
