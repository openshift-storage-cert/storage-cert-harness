package k8s

import "k8s.io/apimachinery/pkg/types"

func kubernetesDiscoveryRequests(history, changed []Record, discovery Discovery) []DiscoveryRequest {
	claims := affectedClaims(changed)
	var requests []DiscoveryRequest
	for _, record := range history {
		target := record.Observation.Resource()
		if discovery != nil && !discovery.Supports(target) {
			continue
		}
		revisit := record.GroupVersionKind() == podKind && consumesClaim(record, claims)
		requests = append(requests, DiscoveryRequest{Resource: target, Version: record.ResourceVersion, Revisit: revisit})
	}
	return requests
}

// A PVC binding or PV change can make an unchanged Pod's attachment discoverable.
func affectedClaims(changed []Record) map[types.NamespacedName]bool {
	claims := make(map[types.NamespacedName]bool)
	for _, record := range changed {
		switch record.GroupVersionKind() {
		case claimKind:
			claims[types.NamespacedName{Namespace: record.Namespace, Name: record.Name}] = true
		case volumeKind:
			for _, link := range record.Relationships {
				if resourceKind(link.Target).GroupKind() == claimKind.GroupKind() {
					claims[types.NamespacedName{Namespace: link.Target.Namespace, Name: link.Target.Name}] = true
				}
			}
		}
	}
	return claims
}

func consumesClaim(pod Record, claims map[types.NamespacedName]bool) bool {
	for _, link := range pod.Relationships {
		target := link.Target
		if link.Consumption && resourceKind(target) == claimKind && claims[types.NamespacedName{Namespace: target.Namespace, Name: target.Name}] {
			return true
		}
	}
	return false
}
