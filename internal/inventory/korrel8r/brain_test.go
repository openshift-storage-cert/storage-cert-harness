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
			brain := NewBrain(client, records{claim: {Relationship: source, Deleted: true}}, nil)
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

func bindingBrain(t *testing.T, evidence records, source *unstructured.Unstructured, relation relation, targets ...*unstructured.Unstructured) *Korrel8rBrain {
	t.Helper()
	start, goal := objectClass(source.GroupVersionKind()), objectClass(relation.kind)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/api/v1alpha1/graphs/goals" {
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"nodes": []any{map[string]any{"class": goal, "result": targets}},
			"edges": []any{map[string]any{"start": start, "goal": goal, "rules": []any{map[string]string{"name": relation.rule}}}},
		})
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	return NewBrain(client, evidence, nil)
}

func TestBoundDisambiguatesTargetsByUID(t *testing.T) {
	for _, sourceKind := range []schema.GroupVersionKind{claimKind, snapshotKind} {
		t.Run(sourceKind.Kind, func(t *testing.T) {
			source := testResource(sourceKind, "work", "disk", "source-uid", map[string]any{"volumeName": "target"})
			if sourceKind == snapshotKind {
				_ = unstructured.SetNestedField(source.Object, "target", "status", "boundVolumeSnapshotContentName")
			}
			key := relatedKey(source)
			r := relationFor(key, source)
			evidence := records{key: {Relationship: source}}
			for _, tc := range []struct {
				name     string
				backrefs []string
				want     string
			}{
				{"single candidate without back-reference UID", []string{""}, "target-0"},
				{"one exact UID among same-name targets", []string{"replacement", "", "source-uid"}, "target-2"},
				{"no UID match", []string{"replacement", ""}, ""},
				{"two distinct UID matches", []string{"source-uid", "source-uid"}, ""},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var targets []*unstructured.Unstructured
					for i, uid := range tc.backrefs {
						target := testResource(r.kind, "", r.name, fmt.Sprintf("target-%d", i), nil)
						spec := map[string]any{"name": key.Name, "namespace": key.Namespace, "uid": uid}
						if err := unstructured.SetNestedMap(target.Object, spec, r.ref...); err != nil {
							t.Fatal(err)
						}
						targets = append(targets, target)
					}
					brain := bindingBrain(t, evidence, source, r, targets...)
					got, err := brain.Related(t.Context(), key)
					if tc.want == "" {
						if err == nil || len(got) != 0 {
							t.Fatalf("expected an ambiguous or unverified target, got %+v, %v", got, err)
						}
					} else if err != nil || len(got) != 1 || string(got[0].UID) != tc.want {
						t.Fatalf("expected %s, got %+v, %v", tc.want, got, err)
					}
				})
			}
		})
	}
}

func TestPodVolumeDisambiguatesReusedClaimName(t *testing.T) {
	old := testResource(claimKind, "work", "claim", "old-uid", map[string]any{"volumeName": "disk"})
	live := testResource(claimKind, "work", "claim", "live-uid", map[string]any{"volumeName": "disk"})
	evidence := records{relatedKey(old): {Relationship: old, Deleted: true}, relatedKey(live): {Relationship: live}}
	for _, uid := range []string{"live-uid", "old-uid", ""} {
		t.Run(fmt.Sprintf("back-reference=%q", uid), func(t *testing.T) {
			target := testResource(pvKind, "", "disk", "pv-uid", map[string]any{
				"claimRef": map[string]any{"name": "claim", "namespace": "work", "uid": uid},
			})
			brain := bindingBrain(t, evidence, live, relationFor(relatedKey(live), live), target)
			got, err := brain.podVolume(t.Context(), "work", "claim")
			if uid == "live-uid" {
				if err != nil || got == nil || got.GetUID() != "pv-uid" {
					t.Fatalf("did not find the live claim's PV: %+v, %v", got, err)
				}
			} else if err == nil || got != nil {
				t.Fatalf("accepted a PV without the live claim UID: %+v, %v", got, err)
			}
		})
	}
}
