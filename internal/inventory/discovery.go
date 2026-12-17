package inventory

import (
	"context"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type Discovery interface {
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

type DiscoveryScope interface {
	Supports(core.Resource) bool
}

type DiscoveryResult struct {
	Resources     []core.Resource
	Relationships []DiscoveredRelationship
	Followups     []DiscoveryFollowup
	payloads      map[resourceID]SourcePayload
}

// AddResource retains discovery fields if the target disappears before its first tracker read.
func (r *DiscoveryResult) AddResource(resource core.Resource, data SourcePayload) {
	r.Resources = append(r.Resources, resource)
	if data != nil {
		if r.payloads == nil {
			r.payloads = make(map[resourceID]SourcePayload)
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

type DiscoveryRecorder interface {
	RecordDiscovery(context.Context, DiscoveryResult) ([]core.Resource, error)
}
