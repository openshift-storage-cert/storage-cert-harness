package inventory

import (
	"cmp"
	"slices"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
)

type Record struct {
	Item              core.Item[k8s.K8sKey]
	LastSeen          time.Time
	SkipCleanupWait   bool
	CleanupWaitReason string
}

func (r Record) Resource() core.Resource {
	key := r.Item.Key
	resource := core.Resource{Source: "kubernetes", Kind: key.GVK.Kind, APIVersion: key.GVK.GroupVersion().String(), Namespace: key.Namespace, Name: key.Name, UID: string(key.UID)}
	if !r.LastSeen.IsZero() {
		resource.LastSeen = r.LastSeen.UTC().Format(time.RFC3339)
	}
	return resource
}

type Inventory struct {
	History, Survivors []Record
	Gaps               []string
}

func (i Inventory) PendingDeletion() []Record {
	return slices.DeleteFunc(slices.Clone(i.Survivors), func(record Record) bool { return record.SkipCleanupWait })
}

func compareRecords(a, b Record) int {
	x, y := a.Item.Key, b.Item.Key
	return cmp.Or(cmp.Compare(x.GVK.String(), y.GVK.String()), cmp.Compare(x.Namespace, y.Namespace), cmp.Compare(x.Name, y.Name), cmp.Compare(x.UID, y.UID))
}
