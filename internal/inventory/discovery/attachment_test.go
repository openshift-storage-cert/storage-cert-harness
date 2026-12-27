package discovery

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

var pvKind = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"}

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
	keys, err := brain.Related(t.Context(), relatedKey(pod))
	if err != nil || len(keys) != 2 || keys[0].UID != "pv-uid" || keys[1].Name != name {
		t.Fatalf("discovery lost the deleted binding: %+v, %v", keys, err)
	}
	if want := (k8s.K8sKey{GVK: attachmentKind, Name: name}); len(objects.gets) != 1 || objects.gets[0] != want {
		t.Fatalf("expected a direct attachment GET for %v, got %v", want, objects.gets)
	}
}

func TestAttachmentFallback(t *testing.T) {
	name := standardAttachmentName("volume-a", "node-a")
	denied := errors.New("attachment LIST forbidden")
	for _, test := range []struct {
		name, mode      string
		found, optional bool
		emptyList       bool
		forbidden       bool
		wantList        int
		want            []string
	}{
		{name: "RWO standard", mode: "ReadWriteOnce", found: true, want: []string{name}},
		{name: "RWX across nodes", mode: "ReadWriteMany", found: true, wantList: 1, want: []string{name, "other-node", "custom"}},
		{name: "required with nonstandard name", mode: "ReadWriteOnce", wantList: 1, want: []string{"custom"}},
		{name: "optional without attachment", mode: "ReadWriteOnce", optional: true},
		{name: "optional RWX with empty LIST", mode: "ReadWriteMany", optional: true, emptyList: true, wantList: 1},
		{name: "list denied", mode: "ReadWriteMany", found: true, forbidden: true, wantList: 1, want: []string{name}},
	} {
		t.Run(test.name, func(t *testing.T) {
			driver := testResource(driverKind, "", "storage.example", "driver-id", map[string]any{"attachRequired": !test.optional})
			named := testAttachment(name, "disk", "storage.example", "node-a")
			objects := fixtureObjects(driver)
			if test.found {
				objects = fixtureObjects(driver, named)
			}
			var lists int
			objects.list = func(kind schema.GroupVersionKind, namespace string) ([]*unstructured.Unstructured, error) {
				lists++
				if kind != attachmentKind || namespace != "" {
					t.Fatalf("unexpected LIST for %s in %q", kind, namespace)
				}
				if test.forbidden {
					return nil, denied
				}
				if test.emptyList {
					return nil, nil
				}
				items := []*unstructured.Unstructured{
					testAttachment("other-node", "disk", "storage.example", "node-b"),
					testAttachment("custom", "disk", "storage.example", "node-a"),
					testAttachment("wrong-driver", "disk", "other.example", "node-a"),
					testAttachment("wrong-pv", "other-disk", "storage.example", "node-a"),
				}
				if test.found {
					items = append(items, named)
				}
				return items, nil
			}
			brain := NewBrain(records{}, objects)
			pv := testResource(pvKind, "", "disk", "pv-id", map[string]any{
				"csi":         map[string]any{"driver": "storage.example", "volumeHandle": "volume-a"},
				"accessModes": []any{test.mode},
			})
			keys, err := brain.ForDiscoveryPass().(*discoveryPass).attachment(t.Context(), pv, "node-a")
			if errors.Is(err, denied) != test.forbidden || (!test.forbidden && err != nil) {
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
			if !slices.Equal(names, test.want) || gets != 1 || lists != test.wantList {
				t.Fatalf("attachments=%v, GETs=%d, LISTs=%d, want %v, 1, %d", names, gets, lists, test.want, test.wantList)
			}
		})
	}
}

func TestAttachmentListIsSharedPerPass(t *testing.T) {
	objects := fixtureObjects()
	var scans int
	objects.list = func(kind schema.GroupVersionKind, namespace string) ([]*unstructured.Unstructured, error) {
		if kind != attachmentKind || namespace != "" {
			t.Fatalf("unexpected LIST for %s in %q", kind, namespace)
		}
		scans++
		return []*unstructured.Unstructured{
			testAttachment("first", "disk-a", "storage.example", "node-a"),
			testAttachment("second", "disk-b", "storage.example", "node-b"),
		}, nil
	}
	brain := NewBrain(records{}, objects)
	for passNum := 1; passNum <= 2; passNum++ {
		pass := brain.ForDiscoveryPass().(*discoveryPass)
		for i, name := range []string{"disk-a", "disk-b"} {
			pv := testResource(pvKind, "", name, "uid-"+name, map[string]any{
				"csi": map[string]any{"driver": "storage.example", "volumeHandle": name}, "accessModes": []any{"ReadWriteMany"},
			})
			items, err := pass.attachment(t.Context(), pv, "node-a")
			if err != nil || len(items) != 1 || items[0].Name != []string{"first", "second"}[i] {
				t.Fatalf("pass %d PV %s: %+v, %v", passNum, name, items, err)
			}
		}
		if scans != passNum {
			t.Fatalf("pass %d encountered %d scans", passNum, scans)
		}
	}
}
