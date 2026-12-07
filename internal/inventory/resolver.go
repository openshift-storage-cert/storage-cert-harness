package inventory

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/watch"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type lookup struct {
	kind   schema.GroupVersionKind
	name   string
	verify lookupVerifier
}

// Lookup verifier values must be comparable for queue deduplication.
type lookupVerifier interface {
	verify(Observation, *Ledger) (bool, error)
}

type executionVerifier struct{}

func (executionVerifier) verify(obj Observation, ledger *Ledger) (bool, error) {
	return obj.ExecutionID == ledger.ExecutionID(), nil
}

func (r *resourceResolver) acceptLookup(target TrackedLookup, obj Object, baseline bool, previous types.UID) (Object, bool, error) {
	request, ok := r.requestsByID[target.Token]
	if !ok {
		return Object{}, false, fmt.Errorf("unknown lookup request %d", target.Token)
	}
	if err := interpretFields(&obj); err != nil {
		return Object{}, false, err
	}
	if baseline {
		return obj, true, nil
	}
	matches, err := request.verify.verify(obj.Observation, r.ledger)
	if err != nil {
		return Object{}, false, err
	}
	return obj, previous == obj.UID || matches, nil
}

func referencesParent(obj, p Observation) bool {
	for _, r := range obj.Relationships {
		if (r.Target.UID == p.UID || (r.Match == MatchByUniqueName && r.Target.UID == "")) && r.Target.GroupVersionKind().GroupKind() == p.GroupVersionKind().GroupKind() && r.Target.Name == p.Name && r.Target.Namespace == p.Namespace {
			return true
		}
	}
	return false
}

// Rules can look up recorded objects.
type recordView interface {
	unique(schema.GroupVersionKind, string, string) (Record, bool)
}

type expansion struct {
	requests []lookup
}

type spreadRule func(Observation, recordView) expansion

type resourceResolver struct {
	ledger        *Ledger
	ledgers       map[string]*Ledger
	requestLookup func(lookup)
	rules         map[schema.GroupVersionKind][]spreadRule
	lookupIDs     map[lookup]uint64
	requestsByID  map[uint64]lookup
}

func (r *resourceResolver) track(request lookup) TrackedLookup {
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
	return TrackedLookup{Kind: request.kind, Name: request.name, Token: id}
}

func (r *resourceResolver) requestExecution(kind schema.GroupVersionKind, name string) {
	if r.requestLookup != nil {
		r.requestLookup(lookup{kind: kind, name: name, verify: executionVerifier{}})
	}
}

func (r *resourceResolver) setLookupGaps(gaps []string) {
	r.ledger.SetLookupGaps(gaps)
}

// observe records an event and requests related lookups after interpreting it.
func (r *resourceResolver) observe(event watch.EventType, item Object, baseline bool, at time.Time) error {
	item.OwnerReferences = slices.Clip(item.OwnerReferences)
	item.Relationships = slices.Clip(item.Relationships)
	record := func(observation Observation) error {
		for _, ledger := range r.ledgers {
			var err error
			if baseline {
				err = ledger.Seed(observation, at)
			} else {
				err = ledger.Observe(event, observation, at)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	if err := record(item.Observation); err != nil {
		return err
	}
	if err := interpretFields(&item); err != nil {
		return err
	}
	if err := record(item.Observation); err != nil {
		return err
	}
	if !baseline && r.requestLookup != nil {
		for _, request := range r.spread(item.Observation) {
			r.requestLookup(request)
		}
	}
	return nil
}

// missing records the result of a named lookup.
func (r *resourceResolver) missing(ref corev1.ObjectReference, at time.Time) error {
	return r.ledger.ObserveMissing(ref, at)
}

// markGap retains current attribution before recording the lost coverage.
func (r *resourceResolver) markGap(kind schema.GroupVersionKind, reason string) {
	for _, ledger := range r.ledgers {
		attributed := resolveInventory(ledger).History
		ledger.RecordGap(kind, reason, attributed)
	}
}

func (r *resourceResolver) unique(kind schema.GroupVersionKind, ns, name string) (Record, bool) {
	records := r.ledger.FindByName(kind, ns, name)
	if len(records) != 1 || records[0].PresentBeforeExecution {
		return Record{}, false
	}
	return records[0], true
}

func newResourceResolver(l *Ledger) resourceResolver {
	attachment := &attachmentRule{nodes: make(map[types.NamespacedName][]string)}
	return resourceResolver{
		ledger:  l,
		ledgers: map[string]*Ledger{l.ExecutionID(): l},
		rules: map[schema.GroupVersionKind][]spreadRule{
			podKind:      {attachment.scheduledPod},
			claimKind:    {boundLookup(volumeKind), attachment.attachmentLookups},
			volumeKind:   {attachment.attachmentLookups},
			snapshotKind: {boundLookup(contentKind)},
			classKind:    {profileLookup},
		},
	}
}

func (r *resourceResolver) spread(changed Observation) []lookup {
	record, ok := r.ledger.GetByUID(changed.UID)
	if !ok || record.PresentBeforeExecution {
		return nil
	}
	var requests []lookup
	for _, rule := range r.rules[changed.GroupVersionKind()] {
		result := rule(changed, r)
		requests = append(requests, result.requests...)
	}
	return requests
}

type bindingVerifier struct{ parent types.UID }

func (v bindingVerifier) verify(obj Observation, ledger *Ledger) (bool, error) {
	parent, found := ledger.GetByUID(v.parent)
	for _, link := range obj.Relationships {
		if link.Match == MatchByUniqueName && link.Target.UID == "" && (!found || !referencesParent(obj, parent.Observation)) {
			return false, fmt.Errorf("%s %s: cannot resolve %s %s/%s by name", obj.Kind, obj.Name, link.Target.Kind, link.Target.Namespace, link.Target.Name)
		}
	}
	return found && referencesParent(obj, parent.Observation), nil
}

func boundLookup(kind schema.GroupVersionKind) spreadRule {
	return func(o Observation, _ recordView) expansion {
		if o.boundVolume == "" {
			return expansion{}
		}
		return expansion{requests: []lookup{{kind: kind, name: o.boundVolume, verify: bindingVerifier{parent: o.UID}}}}
	}
}

type profileVerifier struct{ parent types.UID }

func (v profileVerifier) verify(obj Observation, _ *Ledger) (bool, error) {
	for _, owner := range obj.OwnerReferences {
		if owner.UID == v.parent && owner.Kind == classKind.Kind && owner.Name == obj.Name {
			return true, nil
		}
	}
	return false, nil
}

func profileLookup(o Observation, _ recordView) expansion {
	return expansion{requests: []lookup{{kind: profileKind, name: o.Name, verify: profileVerifier{parent: o.UID}}}}
}

type attachmentRule struct {
	nodes map[types.NamespacedName][]string
}

func (a *attachmentRule) scheduledPod(o Observation, v recordView) expansion {
	var result expansion
	if o.node == "" {
		return result
	}
	for _, r := range o.Relationships {
		if r.Consumption {
			claim := types.NamespacedName{Namespace: r.Target.Namespace, Name: r.Target.Name}
			if !slices.Contains(a.nodes[claim], o.node) {
				a.nodes[claim] = append(a.nodes[claim], o.node)
			}
			result.requests = append(result.requests, attachmentsForClaim(v, claim, []string{o.node})...)
		}
	}
	return result
}

// A Pod, claim, or PV update can supply the last missing part of an attachment lookup.
func (a *attachmentRule) attachmentLookups(o Observation, v recordView) expansion {
	var claims []types.NamespacedName
	if o.GroupVersionKind() == claimKind {
		claims = append(claims, types.NamespacedName{Namespace: o.Namespace, Name: o.Name})
	} else {
		for _, r := range o.Relationships {
			if r.Target.GroupVersionKind() == claimKind {
				claims = append(claims, types.NamespacedName{Namespace: r.Target.Namespace, Name: r.Target.Name})
			}
		}
	}
	var result expansion
	for _, name := range claims {
		result.requests = append(result.requests, attachmentsForClaim(v, name, a.nodes[name])...)
	}
	return result
}

type attachmentVerifier struct {
	parent           types.UID
	pv, node, driver string
}

func (v attachmentVerifier) verify(obj Observation, _ *Ledger) (bool, error) {
	if obj.driver != v.driver || obj.node != v.node {
		return false, nil
	}
	for _, link := range obj.Relationships {
		if link.Target.Name == v.pv {
			return true, nil
		}
	}
	return false, nil
}

func attachmentsForClaim(v recordView, name types.NamespacedName, nodes []string) []lookup {
	claim, ok := v.unique(claimKind, name.Namespace, name.Name)
	if !ok {
		return nil
	}
	pv, ok := v.unique(volumeKind, "", claim.boundVolume)
	if !ok || pv.driver == "" || pv.handle == "" {
		return nil
	}
	if !referencesParent(pv.Observation, claim.Observation) {
		return nil
	}
	var requests []lookup
	for _, node := range nodes {
		attachment := fmt.Sprintf("csi-%x", sha256.Sum256([]byte(pv.handle+pv.driver+node)))
		requests = append(requests, lookup{kind: attachmentKind, name: attachment, verify: attachmentVerifier{parent: pv.UID, pv: pv.Name, node: node, driver: pv.driver}})
	}
	return requests
}

func (r *resourceResolver) Observe(e watch.EventType, o Object, seed bool, at time.Time) error {
	return r.observe(e, o, seed, at)
}
func (r *resourceResolver) MarkGap(k schema.GroupVersionKind, reason string) { r.markGap(k, reason) }
func (r *resourceResolver) Missing(ref corev1.ObjectReference, at time.Time) error {
	return r.missing(ref, at)
}
func (r *resourceResolver) AcceptLookup(k TrackedLookup, o Object, seed bool, old types.UID) (Object, bool, error) {
	return r.acceptLookup(k, o, seed, old)
}
func (r *resourceResolver) SetLookupGaps(gaps []string) { r.setLookupGaps(gaps) }
