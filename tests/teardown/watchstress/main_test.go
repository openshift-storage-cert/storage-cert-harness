package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

func TestLedgerAssessmentCountsDistinctUIDsAndRejectsNoise(t *testing.T) {
	key := k8s.K8sKey{GVK: schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}, Namespace: workloadNamespace, UID: "claim"}
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(file)
	write := func(key k8s.K8sKey) {
		t.Helper()
		record := k8s.Record{Item: core.Item[k8s.K8sKey]{Key: key}}
		if err := encoder.Encode(map[string]k8s.Inventory{"inventory": {History: []k8s.Record{record}}}); err != nil {
			t.Fatal(err)
		}
	}
	write(key)
	write(key)
	claims, pods := map[types.UID]bool{}, map[types.UID]bool{}
	if err := scanLedger(path, "watch-noise-test", claims, pods); err != nil || len(claims) != 1 || len(pods) != 0 {
		t.Fatalf("unexpected ledger assessment: claims=%v pods=%v err=%v", claims, pods, err)
	}
	key.Namespace = "watch-noise-test"
	write(key)
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := scanLedger(path, "watch-noise-test", claims, pods); err == nil {
		t.Fatal("noise entry passed ledger assessment")
	}
}
