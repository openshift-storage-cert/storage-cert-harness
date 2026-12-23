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
	"k8s.io/apimachinery/pkg/types"
)

func TestPodAttachmentAfterClaimAndPVDisappeared(t *testing.T) {
	makeEvidence := func(kind schema.GroupVersionKind, namespace, name, uid string, spec map[string]any) k8s.Evidence {
		object := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		object.SetGroupVersionKind(kind)
		object.SetNamespace(namespace)
		object.SetName(name)
		object.SetUID(types.UID(uid))
		return k8s.Evidence{Relationship: object, Deleted: true}
	}
	pod := makeEvidence(podKind, "work", "app", "pod-uid", map[string]any{
		"nodeName": "node-a", "volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "claim"}}},
	})
	claim := makeEvidence(claimKind, "work", "claim", "claim-uid", map[string]any{"volumeName": "disk"})
	pv := makeEvidence(schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"}, "", "disk", "pv-uid", map[string]any{
		"claimRef": map[string]any{"name": "claim", "namespace": "work", "uid": "claim-uid"},
		"csi":      map[string]any{"driver": "storage.example", "volumeHandle": "volume-a"},
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Start struct{ Objects []unstructured.Unstructured }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Start.Objects) != 1 {
			t.Errorf("invalid graph query: %v", err)
			http.Error(w, "invalid graph query", http.StatusBadRequest)
			return
		}
		name, _, _ := unstructured.NestedString(body.Start.Objects[0].Object, "attachmentName")
		if body.Start.Objects[0].GetUID() != "pv-uid" || name == "" {
			t.Error("missing retained PV evidence or attachment target")
		}
		_, _ = fmt.Fprintf(w, `{"nodes":[{"class":"k8s:VolumeAttachment.v1.storage.k8s.io","result":[{"apiVersion":"storage.k8s.io/v1","kind":"VolumeAttachment","metadata":{"name":%q,"uid":"attachment-uid"},"spec":{"attacher":"storage.example","nodeName":"node-a","source":{"persistentVolumeName":"disk"}}}]}],"edges":[{"start":"k8s:PersistentVolume.v1","goal":"k8s:VolumeAttachment.v1.storage.k8s.io","rules":[{"name":"PVToVolumeAttachment"}]}]}`, name)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	evidence := records{relatedKey(pod.Relationship): pod, relatedKey(claim.Relationship): claim, relatedKey(pv.Relationship): pv}
	keys, err := NewBrain(client, evidence).Related(t.Context(), relatedKey(pod.Relationship))
	if err != nil || len(keys) != 2 || keys[0].UID != "pv-uid" || keys[1].UID != "attachment-uid" {
		t.Fatalf("discovery lost the deleted binding: %+v, %v", keys, err)
	}
}
