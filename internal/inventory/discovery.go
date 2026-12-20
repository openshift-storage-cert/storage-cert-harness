package k8s

import (
	"context"
	"errors"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/runtime"
)

type Discovery interface {
	Supports(core.Resource) bool
	FindRelated(context.Context, core.Resource, ResourceReader) (DiscoveryResult, error)
}

// DiscoveryService stays available through the last inventory query for the plan.
type DiscoveryService interface {
	Discovery
	Close(context.Context) error
}

type DiscoveryRequest struct {
	Resource core.Resource
	Version  string
	Revisit  bool // A dependency changed while the resource itself stayed at the same version.
}

type DiscoveryResult struct {
	Resources     []core.Resource
	Relationships []DiscoveredRelationship
	Followups     []DiscoveryFollowup
	payloads      map[resourceID]runtime.Object
}

// AddResource retains discovery fields if the target disappears before its first tracker read.
func (r *DiscoveryResult) AddResource(resource core.Resource, data runtime.Object) {
	r.Resources = append(r.Resources, resource)
	if data != nil {
		if r.payloads == nil {
			r.payloads = make(map[resourceID]runtime.Object)
		}
		r.payloads[resourceID{resource.Source, resource.UID}] = data
	}
}

// DiscoveryFollowup requests a named lookup with a resolver-owned verification rule.
type DiscoveryFollowup struct {
	request lookup
}

func (f DiscoveryFollowup) Target() core.Resource {
	return core.Resource{Source: f.request.parent.Source, APIVersion: f.request.kind.GroupVersion().String(), Kind: f.request.kind.Kind, Name: f.request.name}
}

func (f DiscoveryFollowup) Parent() core.Resource { return f.request.parent }

type DiscoveredRelationship struct {
	From        core.Resource
	To          core.Resource
	Kind        string
	Consumption bool
	Attribution bool
}

// Korrel8rBrain retains Kubernetes verification behind the typed brain boundary.
type Korrel8rBrain struct {
	Discovery
	reader ResourceReader
	record func(context.Context, DiscoveryResult) ([]core.Resource, error)
}

var _ core.Brain[K8sKey] = (*Korrel8rBrain)(nil)

func (b *Korrel8rBrain) Related(ctx context.Context, key K8sKey) ([]K8sKey, error) {
	result, discoveryErr := b.FindRelated(ctx, key.resource(), b.reader)
	if len(result.Resources)+len(result.Relationships)+len(result.Followups) == 0 {
		return nil, discoveryErr
	}
	accepted, err := b.record(ctx, result)
	targets := make([]K8sKey, 0, len(accepted))
	for _, resource := range accepted {
		targets = append(targets, k8sKey(resource))
	}
	return targets, errors.Join(discoveryErr, err)
}
