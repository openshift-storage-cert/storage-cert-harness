package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func TestClusterWritesInventorySamples(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	cluster := (&Cluster{
		tracker:   NewTracker(nil, nil, nil, nil),
		discovery: testDiscoveryFactory{},
	}).WithInventorySamples(dir)
	execution, err := cluster.BeginExecution(ctx, "sample-attempt", []string{"work"}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()
	key := K8sKey{GVK: claimKind, Namespace: "work", Name: "sampled", UID: "sampled-uid"}
	e := execution.(*ExecutionInventory)
	if !e.submit(ctx, func(l *executionLoop) {
		l.observe(observation{item: core.Item[K8sKey]{Key: key}, created: l.cutoff}, false)
	}) {
		t.Fatal("could not deliver the inventory record")
	}

	path := filepath.Join(dir, "inventory-sample-attempt.jsonl")
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatal("no complete inventory sample was written")
		case <-ticker.C:
			data, err := os.ReadFile(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			line, _, complete := bytes.Cut(data, []byte("\n"))
			if !complete {
				continue
			}
			var sample struct {
				TS        time.Time `json:"ts"`
				Inventory Inventory `json:"inventory"`
			}
			if err := json.Unmarshal(line, &sample); err != nil {
				t.Fatal(err)
			}
			if sample.TS.IsZero() || len(sample.Inventory.History) != 1 || len(sample.Inventory.Survivors) != 1 ||
				sample.Inventory.History[0].Item.Key != key || sample.Inventory.Survivors[0].Item.Key != key {
				t.Fatalf("unexpected sample: %+v", sample)
			}
			return
		}
	}
}
