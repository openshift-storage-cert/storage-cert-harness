package k8s

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

func BenchmarkLedgerObserve(b *testing.B) {
	for _, size := range []int{1000, 25000} {
		b.Run(fmt.Sprintf("R=%d", size), func(b *testing.B) {
			l := ledgerLoop()
			kind := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
			item := observation{created: l.cutoff}
			for i := range size {
				id := strconv.Itoa(i)
				item.item = core.Item[K8sKey]{Key: K8sKey{GVK: kind, Namespace: "work", Name: id, UID: types.UID(id)}}
				item.resourceVersion = id
				l.observe(item, false)
			}
			b.ResetTimer()
			for i := range b.N {
				item.resourceVersion = strconv.Itoa(size + i)
				l.observe(item, false)
			}
		})
	}
}
