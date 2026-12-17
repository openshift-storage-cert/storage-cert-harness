package inventory

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func discoveredID(resource core.Resource) (resourceID, error) {
	if resource.Source == "" || resource.Kind == "" || resource.Name == "" || resource.UID == "" {
		return resourceID{}, fmt.Errorf("incomplete discovered resource identity")
	}
	return resourceID{resource.Source, resource.UID}, nil
}

func sameResourceIdentity(a, b core.Resource) bool {
	return a.Source == b.Source && a.UID == b.UID && a.APIVersion == b.APIVersion &&
		a.Kind == b.Kind && a.Namespace == b.Namespace && a.Name == b.Name
}

// RecordDiscovery returns only the resources that are safe to track.
func (e *ExecutionInventory) RecordDiscovery(ctx context.Context, result DiscoveryResult) (accepted []core.Resource, err error) {
	c := e.coordinator
	if !c.call(func(s *executionState) {
		if err = ctx.Err(); err != nil {
			return
		}
		if len(result.Followups) > 0 && c.session == nil {
			err = fmt.Errorf("discovery follow-up requires a tracking session")
			return
		}
		var verified DiscoveryResult
		verified, err = s.resolver.applyDiscovery(result)
		for _, followup := range verified.Followups {
			c.session.Request(s.register(followup.request))
		}
		accepted = verified.Resources
		s.signal()
	}) {
		return nil, c.ctx.Err()
	}
	return
}

// applyDiscovery rejects identity conflicts and keeps independent, verified branches.
func (r *resourceResolver) applyDiscovery(result DiscoveryResult) (DiscoveryResult, error) {
	var verified DiscoveryResult
	var gaps []error
	observations := make(map[resourceID]Observation, len(result.Resources))
	known := func(resource core.Resource) (Observation, resourceID, bool, error) {
		id, err := discoveredID(resource)
		if err != nil {
			return Observation{}, id, false, err
		}
		observation, found := observations[id]
		if !found {
			record, exists := r.ledger.GetByID(id.source, id.uid)
			observation, found = record.Observation, exists
		}
		if found && !sameResourceIdentity(observation.Resource(), resource) {
			return Observation{}, id, false, fmt.Errorf("discovered resource %s/%s has conflicting identity", id.source, id.uid)
		}
		return observation, id, found, nil
	}
	for _, resource := range result.Resources {
		observation, id, found, err := known(resource)
		if err != nil {
			return verified, err
		}
		if !found {
			observation = Observation{ResourceMetadata: ResourceMetadata{Resource: resource}}
		}
		if observation.payload == nil {
			observation = observation.WithSourceData(result.payloads[id])
		}
		observations[id] = observation
	}

	children := make(map[resourceID][]resourceID)
	for _, relation := range result.Relationships {
		if !relation.Attribution && !relation.Consumption {
			continue
		}
		observation, from, found, err := known(relation.From)
		if err != nil {
			return verified, err
		}
		if !found {
			gaps = append(gaps, fmt.Errorf("discovered relationship source %s/%s is missing", from.source, from.uid))
			continue
		}
		_, to, found, err := known(relation.To)
		if err != nil {
			return verified, err
		}
		if !found {
			gaps = append(gaps, fmt.Errorf("discovered relationship target %s/%s is missing", to.source, to.uid))
			continue
		}
		if relation.Attribution {
			observation.addRelationship(Relationship{Kind: relation.Kind, Target: relation.To, Match: MatchByUID})
			children[to] = append(children[to], from)
		}
		if relation.Consumption {
			observation.addRelationship(Relationship{Kind: relation.Kind, Target: relation.To, Match: MatchByUID, Consumption: true})
		}
		observations[from] = observation
	}

	owned := r.attributedResources(children)
	for _, followup := range result.Followups {
		if followup.request.verify == nil {
			return DiscoveryResult{}, fmt.Errorf("discovery follow-up requires a verified lookup")
		}
		_, parent, found, err := known(followup.Parent())
		if err != nil {
			return DiscoveryResult{}, err
		}
		if !found || !owned[parent] {
			gaps = append(gaps, fmt.Errorf("discovery follow-up parent %s/%s has no attribution to this execution", parent.source, parent.uid))
			continue
		}
		verified.Followups = append(verified.Followups, followup)
	}
	at := time.Now()
	for id, object := range observations {
		if !owned[id] {
			gaps = append(gaps, fmt.Errorf("discovered resource %s/%s has no attribution to this execution", id.source, id.uid))
			continue
		}
		lastSeen := at
		if record, found := r.ledger.GetByID(id.source, id.uid); found {
			lastSeen = record.LastSeen
		}
		if err := r.ledger.Observe(ResourceUpdated, object, lastSeen); err != nil {
			return DiscoveryResult{}, err
		}
	}
	for _, res := range result.Resources {
		if owned[resourceID{res.Source, res.UID}] {
			verified.Resources = append(verified.Resources, res)
		}
	}
	return verified, errors.Join(gaps...)
}

func (r *resourceResolver) attributedResources(children map[resourceID][]resourceID) map[resourceID]bool {
	owned := make(map[resourceID]bool)
	var queue []resourceID
	for _, record := range resolveInventory(r.ledger).History {
		id := resourceID{record.Source, record.UID}
		owned[id] = true
		queue = append(queue, id)
	}
	for i := 0; i < len(queue); i++ {
		for _, child := range children[queue[i]] {
			if owned[child] {
				continue
			}
			if record, found := r.ledger.GetByID(child.source, child.uid); found && record.PresentBeforeExecution {
				continue
			}
			owned[child] = true
			queue = append(queue, child)
		}
	}
	return owned
}
