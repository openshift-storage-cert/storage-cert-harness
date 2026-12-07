package inventory

import (
	"cmp"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type edge struct {
	child        types.UID
	reason       string
	namespaceUID types.UID
}

func matchesOwner(records map[types.UID]Record, ref metav1.OwnerReference, childNamespace string) bool {
	parent, ok := records[ref.UID]
	if !ok || parent.Name != ref.Name || (parent.Namespace != "" && parent.Namespace != childNamespace) {
		return false
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && gv.Version != "" && gv.WithKind(ref.Kind).GroupKind() == parent.GroupVersionKind().GroupKind()
}

type resourceGraph struct {
	records    map[types.UID]Record
	index      map[key][]types.UID
	incomplete map[schema.GroupKind]bool
	gaps       []string
	children   map[types.UID][]edge
	ambiguous  map[types.UID][]types.UID
	unresolved map[types.UID][]corev1.ObjectReference
}

func resolveInventory(l *Ledger) Inventory {
	collectionGaps, lookupGaps := l.CoverageGaps()
	graph := buildGraph(l.List(), collectionGaps, lookupGaps)
	return graph.InventoryFor(l.ExecutionID())
}

func buildGraph(records []Record, collectionGaps map[schema.GroupVersionKind]string, lookupGaps []string) resourceGraph {
	graph := resourceGraph{
		records:    make(map[types.UID]Record, len(records)),
		index:      make(map[key][]types.UID),
		incomplete: make(map[schema.GroupKind]bool),
		gaps:       slices.Clone(lookupGaps),
		children:   make(map[types.UID][]edge),
		ambiguous:  make(map[types.UID][]types.UID),
		unresolved: make(map[types.UID][]corev1.ObjectReference),
	}
	for _, record := range records {
		graph.records[record.UID] = record
		k := objectKey(record.GroupVersionKind(), record.Namespace, record.Name)
		graph.index[k] = append(graph.index[k], record.UID)
	}
	for resource, reason := range collectionGaps {
		graph.gaps = append(graph.gaps, fmt.Sprintf("%s: %s", resource, reason))
		graph.incomplete[resource.GroupKind()] = true
	}
	index, incomplete := graph.index, graph.incomplete
	children, ambiguous := graph.children, graph.ambiguous
	for _, e := range records {
		uid := e.UID
		if e.PresentBeforeExecution {
			continue
		}
		if e.Evidence != "" {
			continue
		}
		for _, owner := range e.OwnerReferences {
			if matchesOwner(graph.records, owner, e.Namespace) {
				children[owner.UID] = append(children[owner.UID], edge{child: uid, reason: "owner " + string(owner.UID)})
			}
		}
		if e.Namespace != "" {
			namespace := namespaceKind
			ids := index[objectKey(namespace, "", e.Namespace)]
			if len(ids) == 1 && !incomplete[namespace.GroupKind()] {
				children[ids[0]] = append(children[ids[0]], edge{uid, "namespace " + string(ids[0]), ids[0]})
			} else {
				ambiguous[uid] = ids
			}
			continue
		}
		for _, link := range e.Relationships {
			if link.Consumption {
				continue
			}
			b := link.Target
			ids := index[objectKey(b.GroupVersionKind(), b.Namespace, b.Name)]
			parent := b.UID
			if link.Match == MatchByUniqueName {
				if len(ids) != 1 || incomplete[b.GroupVersionKind().GroupKind()] {
					ambiguous[uid] = append(ambiguous[uid], ids...)
					if len(ids) == 0 {
						graph.unresolved[uid] = append(graph.unresolved[uid], b)
					}
					continue
				}
				parent = ids[0]
			}
			if slices.Contains(ids, parent) {
				children[parent] = append(children[parent], edge{child: uid, reason: "binding " + string(parent)})
			}
		}
	}
	return graph
}

// InventoryFor attributes graph records to the execution and lists their current states.
func (g resourceGraph) InventoryFor(executionID string) Inventory {
	s := Inventory{Gaps: slices.Clone(g.gaps)}
	owned := map[types.UID]Record{}
	var queue []types.UID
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
	slices.Sort(queue)
	for i := 0; i < len(queue); i++ {
		for _, link := range children[queue[i]] {
			if _, seen := owned[link.child]; seen {
				continue
			}
			r := g.records[link.child]
			r.Evidence = link.reason
			r.NamespaceUID = link.namespaceUID
			if r.Namespace != "" && r.Namespace == owned[queue[i]].Namespace {
				r.NamespaceUID = owned[queue[i]].NamespaceUID
			}
			owned[r.UID] = r
			queue = append(queue, r.UID)
		}
	}
	for uid, ids := range ambiguous {
		if _, ok := owned[uid]; ok {
			continue
		}
		for _, id := range ids {
			if _, ok := owned[id]; ok {
				e := g.records[uid]
				s.Gaps = append(s.Gaps, fmt.Sprintf("%s %s (%s): ambiguous identity", e.Kind, e.Name, uid))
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
			s.Gaps = append(s.Gaps, fmt.Sprintf("%s %s (%s): cannot resolve %s %s/%s by name", record.Kind, record.Name, uid, ref.Kind, ref.Namespace, ref.Name))
		}
	}
	for _, r := range owned {
		for _, link := range r.Relationships {
			if !link.Consumption {
				continue
			}
			ref := link.Target
			ids := index[objectKey(ref.GroupVersionKind(), ref.Namespace, ref.Name)]
			if len(ids) == 1 && !incomplete[ref.GroupVersionKind().GroupKind()] {
				ref.UID = ids[0]
			}
			r.Consumes = append(r.Consumes, ref)
		}
		s.History = append(s.History, r)
	}
	slices.SortFunc(s.History, func(a, b Record) int { return cmp.Compare(a.UID, b.UID) })
	for _, r := range s.History {
		if !r.Deleted {
			s.Survivors = append(s.Survivors, r)
		}
	}
	slices.Sort(s.Gaps)
	return s
}
