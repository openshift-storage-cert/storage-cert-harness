package korrel8r

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type records map[k8s.K8sKey]k8s.Evidence

func (r records) Evidence(key k8s.K8sKey) (k8s.Evidence, bool) {
	evidence, ok := r[key]
	return evidence, ok
}

func (r records) FindEvidence(kind schema.GroupVersionKind, namespace, name string) []k8s.Evidence {
	var matches []k8s.Evidence
	for key, evidence := range r {
		if key.GVK == kind && key.Namespace == namespace && key.Name == name {
			matches = append(matches, evidence)
		}
	}
	return matches
}

func TestRelatedChecksBindingAfterClaimDeletion(t *testing.T) {
	claim := k8s.K8sKey{GVK: claimKind, Namespace: "work", Name: "disk", UID: "claim-1"}
	source := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"volumeName": "pv-1"}}}
	source.SetGroupVersionKind(claim.GVK)
	source.SetNamespace(claim.Namespace)
	source.SetName(claim.Name)
	source.SetUID(claim.UID)
	for _, uid := range []string{"claim-1", "replacement"} {
		t.Run(uid, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodPost || req.URL.Path != "/api/v1alpha1/graphs/goals" {
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				var start struct {
					Start struct {
						Objects []unstructured.Unstructured
					}
				}
				if err := json.NewDecoder(req.Body).Decode(&start); err != nil || len(start.Start.Objects) != 1 || start.Start.Objects[0].GetUID() != claim.UID {
					t.Errorf("missing retained discovery source: %+v, %v", start, err)
				}
				_, _ = fmt.Fprintf(w, `{"nodes":[{"class":"k8s:PersistentVolume.v1","result":[{"apiVersion":"v1","kind":"PersistentVolume","metadata":{"name":"pv-1","uid":"pv-uid"},"spec":{"claimRef":{"namespace":"work","name":"disk","uid":%q}}}]}],"edges":[{"start":"k8s:PersistentVolumeClaim.v1","goal":"k8s:PersistentVolume.v1","rules":[{"name":"PVCToPV"}]}]}`, uid)
			}))
			defer server.Close()
			client, err := NewClient(server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			brain := NewBrain(client, records{claim: {Relationship: source, Deleted: true}})
			keys, err := brain.Related(t.Context(), claim)
			if uid == "claim-1" {
				if err != nil || len(keys) != 1 || keys[0].UID != "pv-uid" {
					t.Fatalf("failed to discover verified PV: %+v, %v", keys, err)
				}
			} else if err == nil || len(keys) != 0 {
				t.Fatalf("accepted a binding to a replacement: %+v, %v", keys, err)
			}
		})
	}
}
