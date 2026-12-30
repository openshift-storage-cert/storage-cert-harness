package k8s

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// These benchmarks quantify the O(R) ledger hot paths that the constant-stream
// tracker redesign tracks in its acceptance table: ownership attribution per
// event, the cleanup-wait scan, the raw per-event update, and memory per
// record as the ledger grows.

var benchPodGVK = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}

func benchKey(namespace, name, uid string) K8sKey {
	return K8sKey{GVK: benchPodGVK, Namespace: namespace, Name: name, UID: types.UID(uid)}
}

func benchUpsert(l executionLedger, collection, key K8sKey, rv string) {
	l.observe(Observation{
		Event:           core.Event[K8sKey]{Type: core.EventUpsert, Key: key, Item: core.Item[K8sKey]{Key: key}},
		Scope:           collection,
		ResourceVersion: rv,
	})
}

func benchNewExecution(workloadNS string) *ExecutionInventory {
	return &ExecutionInventory{
		id: "bench", ledger: newExecutionLedger(),
		workload: map[string]struct{}{workloadNS: {}}, initial: map[K8sKey]struct{}{},
	}
}

// BenchmarkExecutionOwns measures attribution for an unlabelled object in a
// workload namespace: owns scans every ledger record looking for the
// namespace root, so the cost grows with R.
func BenchmarkExecutionOwns(b *testing.B) {
	for _, size := range []int{1000, 8000, 25000} {
		b.Run(fmt.Sprintf("R=%d", size), func(b *testing.B) {
			e := benchNewExecution("ns-0")
			collection := K8sKey{GVK: benchPodGVK, Namespace: "ns-0"}
			e.ledger.collections[collection] = true
			for i := 0; i < size; i++ {
				benchUpsert(e.ledger, collection, benchKey("ns-0", fmt.Sprintf("pod-%d", i), fmt.Sprintf("uid-%d", i)), strconv.Itoa(i+1))
			}
			root := K8sKey{GVK: namespaceKind, Name: "ns-0"}
			e.ledger.observe(Observation{
				Event: core.Event[K8sKey]{Type: core.EventUpsert, Key: root, Item: core.Item[K8sKey]{Key: root}},
				Scope: root, ResourceVersion: strconv.Itoa(size + 1),
				Evidence: Evidence{Labels: map[string]string{kube.ExecutionLabel: "bench"}},
			})
			key := benchKey("ns-0", "unlabelled", "uid-unlabelled")
			record := resourceRecord{observed: true}
			record.item.Key = key
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				e.owns(key, record)
			}
		})
	}
}

// BenchmarkExecutionWaitScan measures hasBlockingSurvivorLocked, the scan
// WaitClean repeats on every change notification. Seeding with deleted
// records forces the full scan before returning false.
func BenchmarkExecutionWaitScan(b *testing.B) {
	for _, size := range []int{1000, 8000, 25000} {
		b.Run(fmt.Sprintf("R=%d", size), func(b *testing.B) {
			e := benchNewExecution("ns-0")
			for i := 0; i < size; i++ {
				key := benchKey("ns-0", fmt.Sprintf("pod-%d", i), fmt.Sprintf("uid-%d", i))
				record := resourceRecord{observed: true, owned: true}
				record.item.Key = key
				record.item.State = core.StateDeleted
				e.ledger.put(key, record)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				e.hasBlockingSurvivorLocked()
			}
		})
	}
}

// BenchmarkLedgerObserve measures the raw per-event ledger update; expected
// flat in R, it is the baseline the indexed hot paths are compared against.
func BenchmarkLedgerObserve(b *testing.B) {
	for _, size := range []int{1000, 25000} {
		b.Run(fmt.Sprintf("R=%d", size), func(b *testing.B) {
			l := newExecutionLedger()
			collection := K8sKey{GVK: benchPodGVK, Namespace: "ns-0"}
			l.collections[collection] = true
			for i := 0; i < size; i++ {
				benchUpsert(l, collection, benchKey("ns-0", fmt.Sprintf("pod-%d", i), fmt.Sprintf("uid-%d", i)), strconv.Itoa(i+1))
			}
			key := benchKey("ns-0", "pod-0", "uid-0")
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				benchUpsert(l, collection, key, strconv.Itoa(size+i+1))
			}
		})
	}
}

// BenchmarkLedgerRecordMemory reports allocation for seeding 25k records;
// bytes-per-record is B/op divided by the seed size.
func BenchmarkLedgerRecordMemory(b *testing.B) {
	const size = 25000
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		l := newExecutionLedger()
		collection := K8sKey{GVK: benchPodGVK, Namespace: "ns-0"}
		l.collections[collection] = true
		for j := 0; j < size; j++ {
			benchUpsert(l, collection, benchKey("ns-0", fmt.Sprintf("pod-%d", j), fmt.Sprintf("uid-%d", j)), strconv.Itoa(j+1))
		}
	}
}
