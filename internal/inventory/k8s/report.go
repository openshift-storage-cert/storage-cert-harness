package k8s

import (
	"cmp"
	"slices"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
)

type Record struct {
	Item              core.Item[K8sKey]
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

func (i *Inventory) sortAndCollectSurvivors() {
	slices.Sort(i.Gaps)
	slices.SortFunc(i.History, compareRecords)
	for _, record := range i.History {
		if record.Item.State != core.StateDeleted {
			i.Survivors = append(i.Survivors, record)
		}
	}
}

func (r Record) blocksCleanupWait() bool {
	return !r.SkipCleanupWait
}

func (i Inventory) cleanupResult() inventory.CleanupResult {
	result := inventory.CleanupResult{Gaps: i.Gaps}
	for _, r := range i.Survivors {
		if r.blocksCleanupWait() {
			result.NotDeleted = append(result.NotDeleted, r.Resource())
		} else {
			reason := r.CleanupWaitReason
			if reason == "" {
				reason = "Marked to skip cleanup wait"
			}
			result.ExcludedFromWait = append(result.ExcludedFromWait, core.CleanupExclusion{Resource: r.Resource(), Reason: reason})
		}
	}
	return result
}

func compareRecords(a, b Record) int {
	x, y := a.Item.Key, b.Item.Key
	return cmp.Or(cmp.Compare(x.GVK.String(), y.GVK.String()), cmp.Compare(x.Namespace, y.Namespace), cmp.Compare(x.Name, y.Name), cmp.Compare(x.UID, y.UID))
}
