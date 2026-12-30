package discovery

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

var pvGVK = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"}

func testResource(kind schema.GroupVersionKind, ns, name, uid string, spec map[string]any) *unstructured.Unstructured {
	object := &unstructured.Unstructured{Object: make(map[string]any)}
	if spec != nil {
		object.Object["spec"] = spec
	}
	object.SetGroupVersionKind(kind)
	object.SetNamespace(ns)
	object.SetName(name)
	object.SetUID(types.UID(uid))
	return object
}

func testAttachment(name, pv, driver, node string) *unstructured.Unstructured {
	return testResource(attachmentKind, "", name, "uid-"+name, map[string]any{
		"source": map[string]any{"persistentVolumeName": pv}, "attacher": driver, "nodeName": node,
	})
}

func standardAttachmentName(handle, node string) string {
	return fmt.Sprintf("csi-%x", sha256.Sum256([]byte(handle+"storage.example"+node)))
}

func TestPodAttachmentAfterClaimAndPVDisappeared(t *testing.T) {
	pod := testResource(podKind, "work", "app", "pod-uid", map[string]any{
		"nodeName": "node-a", "volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "claim"}}},
	})
	claim := testResource(claimKind, "work", "claim", "claim-uid", map[string]any{"volumeName": "disk"})
	pv := testResource(pvKind, "", "disk", "pv-uid", map[string]any{
		"claimRef": map[string]any{"name": "claim", "namespace": "work", "uid": "claim-uid"},
		"csi":      map[string]any{"driver": "storage.example", "volumeHandle": "volume-a"},
	})
	name := standardAttachmentName("volume-a", "node-a")
	evidence := records{
		relatedKey(pod): {Relationship: pod, Deleted: true}, relatedKey(claim): {Relationship: claim, Deleted: true},
		relatedKey(pv): {Relationship: pv, Deleted: true},
	}
	objects := fixtureObjects(testAttachment(name, "disk", "storage.example", "node-a"))
	brain := NewBrain(evidence, objects)
	keys, err := brain.Pass().Related(t.Context(), relatedKey(pod))
	if err != nil || len(keys) != 2 || keys[0].UID != "pv-uid" || keys[1].Name != name {
		t.Fatalf("discovery lost the deleted binding: %+v, %v", keys, err)
	}
	if want := (k8s.K8sKey{GVK: attachmentKind, Name: name}); len(objects.gets) != 1 || objects.gets[0] != want {
		t.Fatalf("expected a direct attachment GET for %v, got %v", want, objects.gets)
	}
}

func TestAttachmentFallback(t *testing.T) {
	name := standardAttachmentName("volume-a", "node-a")
	for _, test := range []struct {
		name, mode      string
		found, optional bool
		noEvidence      bool
		wantGets        int
		want            []string
	}{
		{name: "RWO standard", mode: "ReadWriteOnce", found: true, wantGets: 0, want: []string{name}},
		{name: "RWX across nodes", mode: "ReadWriteMany", found: true, wantGets: 0, want: []string{name, "custom", "other-node"}},
		{name: "required with nonstandard name", mode: "ReadWriteOnce", wantGets: 1, want: []string{"custom"}},
		{name: "optional without attachment", mode: "ReadWriteOnce", optional: true, wantGets: 1},
		{name: "optional RWX with no evidence", mode: "ReadWriteMany", optional: true, noEvidence: true, wantGets: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			driver := testResource(driverKind, "", "storage.example", "driver-id", map[string]any{"attachRequired": !test.optional})
			named := testAttachment(name, "disk", "storage.example", "node-a")
			objects := fixtureObjects(driver)
			if test.found {
				objects = fixtureObjects(driver, named)
			}
			// Attachment candidates come from the admit-all stream's evidence;
			// LIST is the RWX/no-evidence fallback path; it must NOT fire
			// when evidence already answers.
			objects.list = func(kind schema.GroupVersionKind, namespace string) ([]*unstructured.Unstructured, error) {
				if kind != attachmentKind || namespace != "" {
					t.Fatalf("unexpected LIST for %s in %q", kind, namespace)
				}
				if !test.noEvidence {
					t.Fatalf("LIST fired despite evidence being available")
				}
				if test.optional {
					return nil, nil // optional: no attachments exist
				}
				return []*unstructured.Unstructured{
					testAttachment("other-node", "disk", "storage.example", "node-b"),
					testAttachment("custom", "disk", "storage.example", "node-a"),
					testAttachment("wrong-driver", "disk", "other.example", "node-a"),
					testAttachment("wrong-pv", "other-disk", "storage.example", "node-a"),
				}, nil
			}
			evidence := records{}
			if !test.noEvidence {
				for _, item := range []*unstructured.Unstructured{
					testAttachment("other-node", "disk", "storage.example", "node-b"),
					testAttachment("custom", "disk", "storage.example", "node-a"),
					testAttachment("wrong-driver", "disk", "other.example", "node-a"),
					testAttachment("wrong-pv", "other-disk", "storage.example", "node-a"),
				} {
					evidence[relatedKey(item)] = k8s.Evidence{Relationship: (RelationshipProjector{}).Project(item)}
				}
				if test.found {
					evidence[relatedKey(named)] = k8s.Evidence{Relationship: (RelationshipProjector{}).Project(named)}
				}
			}
			brain := NewBrain(evidence, objects)
			pv := testResource(pvKind, "", "disk", "pv-id", map[string]any{
				"csi":         map[string]any{"driver": "storage.example", "volumeHandle": "volume-a"},
				"accessModes": []any{test.mode},
			})
			keys, err := brain.Pass().(*discoveryPass).attachment(t.Context(), pv, "node-a")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var names []string
			for _, key := range keys {
				names = append(names, key.Name)
			}
			var gets int
			for _, key := range objects.gets {
				if key.GVK == attachmentKind {
					gets++
				}
			}
			if !slices.Equal(names, test.want) || gets != test.wantGets {
				t.Fatalf("attachments=%v, GETs=%d, want %v, %d", names, gets, test.want, test.wantGets)
			}
		})
	}
}

func TestAttachmentEvidenceSharedPerPass(t *testing.T) {
	objects := fixtureObjects()
	objects.list = func(kind schema.GroupVersionKind, namespace string) ([]*unstructured.Unstructured, error) {
		t.Fatalf("attachment candidates must come from evidence, not a LIST for %s", kind)
		return nil, nil
	}
	evidence := records{}
	for _, item := range []*unstructured.Unstructured{
		testAttachment("first", "disk-a", "storage.example", "node-a"),
		testAttachment("second", "disk-b", "storage.example", "node-b"),
	} {
		evidence[relatedKey(item)] = k8s.Evidence{Relationship: (RelationshipProjector{}).Project(item)}
	}
	brain := NewBrain(evidence, objects)
	for passNum := 1; passNum <= 2; passNum++ {
		pass := brain.Pass().(*discoveryPass)
		for i, name := range []string{"disk-a", "disk-b"} {
			pv := testResource(pvKind, "", name, "uid-"+name, map[string]any{
				"csi": map[string]any{"driver": "storage.example", "volumeHandle": name}, "accessModes": []any{"ReadWriteMany"},
			})
			items, err := pass.attachment(t.Context(), pv, "node-a")
			if err != nil || len(items) != 1 || items[0].Name != []string{"first", "second"}[i] {
				t.Fatalf("pass %d PV %s: %+v, %v", passNum, name, items, err)
			}
		}
	}
}

// TestAttachmentsSkipDeletedEvidence pins the convergence rule: a deleted
// attachment drops out of the candidate set once the stream relists.
func TestAttachmentsSkipDeletedEvidence(t *testing.T) {
	live := testAttachment("csi-live", "disk", "storage.example", "node-a")
	dead := testAttachment("csi-dead", "disk", "storage.example", "node-a")
	evidence := records{
		relatedKey(live): {Relationship: (RelationshipProjector{}).Project(live)},
		relatedKey(dead): {Relationship: (RelationshipProjector{}).Project(dead), Deleted: true},
	}
	pass := &discoveryPass{Brain: NewBrain(evidence, fixtureObjects())}
	attachments, err := pass.attachmentsFor(t.Context(), "disk")
	if err != nil {
		t.Fatal(err)
	}
	if len(attachments) != 1 || attachments[0].GetName() != "csi-live" {
		t.Fatalf("expected only the live attachment, got %+v", attachments)
	}
}
