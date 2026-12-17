package inventory

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type edge struct {
	child        resourceID
	reason       string
	namespaceUID string
}

func matchesOwner(parent Record, ref OwnerReference, childNamespace string) bool {
	if parent.UID == "" || parent.Name != ref.Name || (parent.Namespace != "" && parent.Namespace != childNamespace) {
		return false
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && gv.Version != "" && gv.WithKind(ref.Kind).GroupKind() == parent.GroupVersionKind().GroupKind()
}

type resourceGraph struct {
	records    map[resourceID]Record
	index      map[ledgerKey][]resourceID
	incomplete map[ledgerKey]bool
	gaps       []string
	children   map[resourceID][]edge
	ambiguous  map[resourceID][]resourceID
	unresolved map[resourceID][]core.Resource
}

func resolveInventory(l *Ledger) Inventory {
	collectionGaps, lookupGaps := l.CoverageGaps()
	graph := buildGraph(l.List(), collectionGaps, lookupGaps)
	return graph.InventoryFor(l.ExecutionID())
}

func buildGraph(records []Record, collectionGaps map[ResourceKind]string, lookupGaps []string) resourceGraph {
	graph := resourceGraph{
		records:    make(map[resourceID]Record, len(records)),
		index:      make(map[ledgerKey][]resourceID),
		incomplete: make(map[ledgerKey]bool),
		gaps:       slices.Clone(lookupGaps),
		children:   make(map[resourceID][]edge),
		ambiguous:  make(map[resourceID][]resourceID),
		unresolved: make(map[resourceID][]core.Resource),
	}
	for _, record := range records {
		id := resourceID{record.Source, record.UID}
		graph.records[id] = record
		k := resourceNameKey(record.ResourceMetadata.Resource)
		graph.index[k] = append(graph.index[k], id)
	}
	for resource, reason := range collectionGaps {
		graph.gaps = append(graph.gaps, fmt.Sprintf("%s: %s", schema.FromAPIVersionAndKind(resource.APIVersion, resource.Kind), reason))
		graph.incomplete[ledgerObjectKey(resource, "", "")] = true
	}
	index, incomplete := graph.index, graph.incomplete
	children, ambiguous := graph.children, graph.ambiguous
	for _, e := range records {
		id := resourceID{e.Source, e.UID}
		if e.PresentBeforeExecution {
			continue
		}
		if e.Evidence != "" {
			continue
		}
		for _, owner := range e.OwnerReferences {
			parent := resourceID{e.Source, owner.UID}
			if matchesOwner(graph.records[parent], owner, e.Namespace) {
				children[parent] = append(children[parent], edge{child: id, reason: "owner " + owner.UID})
			}
		}
		if e.Namespace != "" && (e.Source == kubernetesSource || e.Source == "") {
			namespace := ResourceKind{Source: e.Source, APIVersion: "v1", Kind: namespaceKind.Kind}
			ids := index[ledgerObjectKey(namespace, "", e.Namespace)]
			if len(ids) == 1 && !incomplete[ledgerObjectKey(namespace, "", "")] {
				children[ids[0]] = append(children[ids[0]], edge{id, "namespace " + ids[0].uid, ids[0].uid})
			} else {
				ambiguous[id] = ids
			}
		}
		for _, link := range e.Relationships {
			if link.Consumption {
				continue
			}
			b := link.Target
			if b.Source == "" {
				b.Source = e.Source
			}
			key := resourceNameKey(b)
			ids := index[key]
			parent := resourceID{b.Source, b.UID}
			if link.Match == MatchByUniqueName {
				if len(ids) != 1 || incomplete[key.collection()] {
					ambiguous[id] = append(ambiguous[id], ids...)
					if len(ids) == 0 {
						graph.unresolved[id] = append(graph.unresolved[id], b)
					}
					continue
				}
				parent = ids[0]
			}
			if slices.Contains(ids, parent) {
				children[parent] = append(children[parent], edge{child: id, reason: "binding " + parent.uid})
			}
		}
	}
	return graph
}

// InventoryFor attributes graph records to the execution and lists their current states.
func (g resourceGraph) InventoryFor(executionID string) Inventory {
	s := Inventory{Gaps: slices.Clone(g.gaps)}
	owned := map[resourceID]Record{}
	var queue []resourceID
	for uid, record := range g.records {
		if record.PresentBeforeExecution {
			continue
		}
		if record.Evidence != "" {
			owned[uid] = record
			queue = append(queue, uid)
		} else if executionID != "" && record.ExecutionID == executionID {
			record.Evidence = "execution label"
			owned[uid] = record
			queue = append(queue, uid)
		}
	}
	index, incomplete := g.index, g.incomplete
	children, ambiguous := g.children, g.ambiguous
	slices.SortFunc(queue, compareResourceID)
	for i := 0; i < len(queue); i++ {
		for _, link := range children[queue[i]] {
			if _, seen := owned[link.child]; seen {
				continue
			}
			r := g.records[link.child]
			r.Evidence = link.reason
			r.NamespaceUID = link.namespaceUID
			if r.Namespace != "" && r.Source == queue[i].source && r.Namespace == owned[queue[i]].Namespace {
				r.NamespaceUID = owned[queue[i]].NamespaceUID
			}
			owned[link.child] = r
			queue = append(queue, link.child)
		}
	}
	for uid, ids := range ambiguous {
		if _, ok := owned[uid]; ok {
			continue
		}
		for _, id := range ids {
			if _, ok := owned[id]; ok {
				e := g.records[uid]
				s.Gaps = append(s.Gaps, fmt.Sprintf("%s %s (%s): ambiguous identity", e.Kind, e.Name, uid.uid))
				break
			}
		}
	}
	for uid, references := range g.unresolved {
		if _, ok := owned[uid]; !ok {
			continue
		}
		for _, ref := range references {
			record := g.records[uid]
			s.Gaps = append(s.Gaps, fmt.Sprintf("%s %s (%s): cannot resolve %s %s/%s by name", record.Kind, record.Name, uid.uid, ref.Kind, ref.Namespace, ref.Name))
		}
	}
	for _, r := range owned {
		for _, link := range r.Relationships {
			if !link.Consumption {
				continue
			}
			ref := link.Target
			if ref.Source == "" {
				ref.Source = r.Source
			}
			key := resourceNameKey(ref)
			ids := index[key]
			if ref.UID == "" && len(ids) == 1 && !incomplete[key.collection()] {
				ref.UID = ids[0].uid
			}
			if !slices.ContainsFunc(r.Consumes, func(other core.Resource) bool { return sameResourceIdentity(other, ref) }) {
				r.Consumes = append(r.Consumes, ref)
			}
		}
		s.History = append(s.History, r)
	}
	slices.SortFunc(s.History, func(a, b Record) int {
		return compareResourceID(resourceID{a.Source, a.UID}, resourceID{b.Source, b.UID})
	})
	for _, r := range s.History {
		if !r.Deleted {
			s.Survivors = append(s.Survivors, r)
		}
	}
	slices.Sort(s.Gaps)
	return s
}

// PendingDeletion lists surviving resources that block cleanup.
func (s Inventory) PendingDeletion() []Record {
	var pending []Record
	for _, record := range s.Survivors {
		if !record.SkipCleanupWait {
			pending = append(pending, record)
		}
	}
	return pending
}

func resourceNameKey(resource core.Resource) ledgerKey {
	kind := ResourceKind{Source: resource.Source, APIVersion: resource.APIVersion, Kind: resource.Kind}
	return ledgerObjectKey(kind, resource.Namespace, resource.Name)
}

func (key ledgerKey) collection() ledgerKey {
	key.namespace, key.name = "", ""
	return key
}

func compareResourceID(a, b resourceID) int {
	return cmp.Or(cmp.Compare(a.uid, b.uid), cmp.Compare(a.source, b.source))
}
