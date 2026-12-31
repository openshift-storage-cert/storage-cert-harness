package k8s

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var ErrUnprojectableObject = errors.New("unprojectable Kubernetes object")

// DiscoveryObject carries relationship evidence and the matching lifecycle observation for API reads.
type DiscoveryObject struct {
	Relationship *unstructured.Unstructured
	observed     *observation
}

func (o *DiscoveryObject) Key() K8sKey { return keyFor(o.Relationship) }

func (t *K8sTracker) GetObject(ctx context.Context, key K8sKey) (*DiscoveryObject, bool, error) {
	item, found, err := t.getObservation(ctx, key)
	if !found || err != nil {
		return nil, false, err
	}
	if item.evidence.Relationship == nil {
		return nil, false, ErrUnprojectableObject
	}
	return &DiscoveryObject{Relationship: item.evidence.Relationship, observed: &item}, true, nil
}

func (t *K8sTracker) getObservation(ctx context.Context, key K8sKey) (observation, bool, error) {
	client, err := t.resource(key)
	if err != nil {
		return observation{}, false, err
	}
	item, found, err := read(ctx, target{key: key, client: client})
	if !found || err != nil {
		return observation{}, false, err
	}
	return t.projectObservation(item), true, nil
}
