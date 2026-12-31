package main

import (
	"context"
	"fmt"
	"log"
	"sync"
	"sync/atomic"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

type noiseTarget struct {
	api  dynamic.ResourceInterface
	name string
}

type traffic struct {
	writes, failures atomic.Int64
	stop             context.CancelFunc
	workers          sync.WaitGroup
}

func startTraffic(ctx context.Context, targets []noiseTarget) *traffic {
	ctx, stop := context.WithCancel(ctx)
	t := &traffic{stop: stop}
	for _, target := range targets {
		t.workers.Go(func() {
			for revision := 0; ctx.Err() == nil; revision++ {
				data := []byte(fmt.Sprintf(`{"metadata":{"annotations":{"stress.storage-cert.openshift.io/revision":"%d"}}}`, revision))
				_, err := target.api.Patch(ctx, target.name, types.MergePatchType, data, metav1.PatchOptions{})
				if err == nil {
					t.writes.Add(1)
				} else if ctx.Err() == nil {
					if t.failures.Add(1) == 1 {
						log.Printf("first background write failure: %v", err)
					}
				}
			}
		})
	}
	return t
}

func (t *traffic) close() {
	t.stop()
	t.workers.Wait()
}

func seedTraffic(ctx context.Context, client dynamic.Interface, ns string) ([]noiseTarget, error) {
	var targets []noiseTarget
	for i := range 48 {
		kind, resource := "Pod", "pods"
		spec := map[string]any{
			"schedulingGates": []any{map[string]any{"name": "stress.storage-cert.openshift.io/hold"}},
			"securityContext": map[string]any{"runAsNonRoot": true, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
			"containers": []any{map[string]any{
				"name": "pause", "image": "registry.k8s.io/pause:3.1", "securityContext": map[string]any{
					"allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []any{"ALL"}},
				},
			}},
		}
		if i%2 == 0 {
			kind, resource = "PersistentVolumeClaim", "persistentvolumeclaims"
			spec = map[string]any{
				"volumeName": ns + "-unbound", "storageClassName": "", "accessModes": []any{"ReadWriteOnce"},
				"resources": map[string]any{"requests": map[string]any{"storage": "1Mi"}},
			}
		}
		if i%3 == 0 {
			kind, resource, spec = "ConfigMap", "configmaps", nil
		}
		name := fmt.Sprintf("stress-%02d", i)
		item := object(kind, name)
		if spec != nil {
			item.Object["spec"] = spec
		}
		api := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: resource}).Namespace(ns)
		if _, err := api.Create(ctx, item, metav1.CreateOptions{}); err != nil {
			return nil, fmt.Errorf("seed %s %s: %w", kind, name, err)
		}
		targets = append(targets, noiseTarget{api, name})
	}
	return targets, nil
}
