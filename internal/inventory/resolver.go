package inventory

import (
	"fmt"
	"slices"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type lookup struct {
	kind      schema.GroupVersionKind
	namespace string
	name      string
	verify    lookupVerifier
	parent    core.Resource
}

// Lookup verifiers must be comparable because lookup is a map key.
type lookupVerifier interface {
	verify(Observation, string) bool
}

type executionVerifier struct{}

func (executionVerifier) verify(obj Observation, executionID string) bool {
	return obj.ExecutionID == executionID
}

func (r *resourceResolver) acceptLookup(token uint64, obj Observation, baseline bool, previous string) (Observation, bool, error) {
	request, ok := r.requestsByID[token]
	if !ok {
		return Observation{}, false, fmt.Errorf("unknown lookup request %d", token)
	}
	if baseline {
		return obj, true, nil
	}
	matches := request.verify.verify(obj, r.ledger.ExecutionID())
	if parent := request.parent; parent.UID != "" {
		if !matches {
			return Observation{}, false, fmt.Errorf("%s %s: failed verification against %s %s", obj.Kind, obj.Name, parent.Kind, parent.Name)
		}
		obj.addRelationship(Relationship{Target: parent, Match: MatchByUID})
	}
	return obj, previous == obj.UID || matches, nil
}

type resourceResolver struct {
	ledger       *Ledger
	lookupIDs    map[lookup]uint64
	requestsByID map[uint64]lookup
}

func (r *resourceResolver) track(request lookup) (TrackedLookup, bool) {
	if r.lookupIDs == nil {
		r.lookupIDs = make(map[lookup]uint64)
		r.requestsByID = make(map[uint64]lookup)
	}
	id, ok := r.lookupIDs[request]
	if !ok {
		id = uint64(len(r.lookupIDs)) + 1
		r.lookupIDs[request] = id
		r.requestsByID[id] = request
	}
	return TrackedLookup{Kind: request.kind, Namespace: request.namespace, Name: request.name, Token: id}, !ok
}

func (r *resourceResolver) history() []Record { return resolveInventory(r.ledger).History }

func (r *resourceResolver) setLookupGaps(gaps []string) {
	r.ledger.SetLookupGaps(gaps)
}

// observe records the event and its relationships in the execution ledger.
func (r *resourceResolver) observe(event ResourceEventType, item Observation, baseline bool, at time.Time) error {
	item.OwnerReferences = slices.Clip(item.OwnerReferences)
	item.Relationships = slices.Clip(item.Relationships)
	item = retainEvidence(r.ledger, item)
	if baseline {
		return r.ledger.Seed(item, at)
	}
	return r.ledger.Observe(event, item, at)
}

// missing records the result of a named lookup.
func (r *resourceResolver) missing(ref core.Resource, at time.Time) error {
	return r.ledger.ObserveMissingResource(ref.Source, ref.UID, at)
}

// markGap retains current attribution before recording the lost coverage.
func (r *resourceResolver) markGap(kind ResourceKind, reason string) {
	r.ledger.RecordGap(kind, reason, resolveInventory(r.ledger).History)
}

func newResourceResolver(l *Ledger) resourceResolver {
	return resourceResolver{ledger: l}
}

// AttachmentBinding verifies both discovered attachments and later tracker observations.
type AttachmentBinding struct {
	Volume       core.Resource
	Driver, Node string
}

func (v AttachmentBinding) Matches(volume, driver, node string) bool {
	return v.Driver != "" && v.Node != "" && v.Driver == driver && v.Node == node && v.Volume.Name == volume
}

func (v AttachmentBinding) Followup(name string) (DiscoveryFollowup, error) {
	pv := v.Volume
	if pv.Source != kubernetesSource || resourceKind(pv) != volumeKind || pv.Namespace != "" || pv.UID == "" || pv.Name == "" || name == "" || v.Driver == "" || v.Node == "" {
		return DiscoveryFollowup{}, fmt.Errorf("invalid attachment lookup for PV %q on node %q", pv.Name, v.Node)
	}
	v.Volume.LastSeen = ""
	return DiscoveryFollowup{request: lookup{kind: attachmentKind, name: name, verify: v, parent: v.Volume}}, nil
}

// retainEvidence keeps previously established links across sparse updates.
func retainEvidence(ledger *Ledger, o Observation) Observation {
	e, exists := ledger.GetByID(o.Source, o.UID)
	if !exists {
		return o
	}
	if o.ExecutionID == "" {
		o.ExecutionID = e.ExecutionID
	}
	if len(o.Relationships) == 0 {
		o.Relationships = e.Relationships
	} else {
		for _, link := range e.Relationships {
			// An observed target UID remains evidence after a rebind.
			if link.Consumption || (link.Match == MatchByUID && link.Target.UID != "") {
				o.addRelationship(link)
			}
		}
	}
	for _, owner := range e.OwnerReferences {
		if !slices.ContainsFunc(o.OwnerReferences, func(ref OwnerReference) bool { return ref.UID == owner.UID }) {
			o.OwnerReferences = append(o.OwnerReferences, owner)
		}
	}
	return o
}
