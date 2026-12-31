package k8s

import (
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestRelatedWatchUsesRegisteredRule(t *testing.T) {
	kind := schema.GroupVersionKind{Group: "test.example", Version: "v1", Kind: "Dependent"}
	parent := K8sKey{GVK: claimKind, Namespace: "work", Name: "disk"}
	tracker := NewTracker(nil, nil, nil, testProjector{})
	tracker.watchRules = map[schema.GroupVersionKind]ParentReference{
		kind: func(object *unstructured.Unstructured) K8sKey {
			if object.Object["parent"] == parent.Name {
				return parent
			}
			return K8sKey{}
		},
	}
	attempt := &ExecutionInventory{ctx: t.Context(), relatedEvents: make(chan relatedEvent, 1)}
	tracker.register(attempt)
	defer tracker.unregister(attempt)
	stream := &kindStream{tracker: tracker, gvk: kind, parent: tracker.watchRules[kind]}
	object := &unstructured.Unstructured{Object: map[string]any{"parent": "other"}}
	object.SetGroupVersionKind(kind)
	object.SetName("custom")
	object.SetUID("child-uid")
	object.SetResourceVersion("10")
	if err := stream.deliver(object, false); err != nil || len(attempt.relatedEvents) != 0 {
		t.Fatalf("watch accepted an event with no parent reference: %v", err)
	}
	object.Object["parent"] = parent.Name
	if err := stream.deliver(object, true); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-attempt.relatedEvents:
		if event.parent != parent || event.item.item.Key.UID != object.GetUID() || event.item.item.State != core.StateDeleted {
			t.Fatalf("watch lost the rule's parent or the child's lifecycle: %+v", event)
		}
	default:
		t.Fatal("watch did not deliver the rule's match")
	}
}

func TestRelatedEventsRetryByParentIdentity(t *testing.T) {
	loop := ledgerLoop()
	loop.pendingRelated = make(map[K8sKey]map[K8sKey]relatedEvent)
	parent := K8sKey{GVK: claimKind, Namespace: "work", Name: "disk", UID: "expected"}
	child := K8sKey{GVK: schema.GroupVersionKind{Group: "test.example", Version: "v1", Kind: "Dependent"}, Name: "unconventional", UID: "child"}
	now := time.Now()
	event := relatedEvent{
		parent: parent, expires: now.Add(relatedEventLifetime),
		item: observation{item: core.Item[K8sKey]{Key: child}, resourceVersion: "10"},
	}
	loop.observeRelated(event)
	event.item.resourceVersion = "11"
	event.item.item.State = core.StateDeleted
	loop.observeRelated(event)
	if loop.pendingRelatedCount != 1 {
		t.Fatalf("expected one deferred event for the child UID, got %d", loop.pendingRelatedCount)
	}

	other := parent
	other.UID = "other"
	loop.observe(observation{item: core.Item[K8sKey]{Key: other}}, true)
	if _, found := loop.ledger.resources[child]; found || loop.pendingRelatedCount != 1 {
		t.Fatal("a same-name parent with the wrong UID consumed the deferred event")
	}
	loop.observe(observation{item: core.Item[K8sKey]{Key: parent}}, true)
	record := loop.ledger.resources[child]
	if !record.owned || record.item.State != core.StateDeleted || record.resourceVersion != "11" || loop.pendingRelatedCount != 0 {
		t.Fatalf("parent adoption did not record the latest deferred event: %+v", record)
	}

	event.parent.Name = "unrelated"
	event.item.item.Key.Name = "unrelated-child"
	loop.observeRelated(event)
	loop.expireRelated(now.Add(relatedEventLifetime))
	if _, found := loop.ledger.resources[event.item.item.Key]; found || loop.pendingRelatedCount != 0 {
		t.Fatal("an unrelated event survived expiration")
	}
}
