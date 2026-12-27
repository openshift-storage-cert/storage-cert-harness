package korrel8r

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

var pvKind = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"}

const attachmentPath = "/apis/storage.k8s.io/v1/volumeattachments"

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

func testAttachmentBrain(t *testing.T, evidence records, handler http.HandlerFunc) *Korrel8rBrain {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	kubeClient, err := dynamic.NewForConfig(&rest.Config{Host: server.URL, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	return NewBrain(client, evidence, func(context.Context) (dynamic.ResourceInterface, error) {
		return kubeClient.Resource(attachmentResource), nil
	})
}

func writeStatus(w http.ResponseWriter, code int, reason metav1.StatusReason) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
		Status:   metav1.StatusFailure, Code: int32(code), Reason: reason,
	})
}

func writeAttachmentList(w http.ResponseWriter, token string, items ...*unstructured.Unstructured) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"apiVersion": attachmentKind.GroupVersion().String(), "kind": "VolumeAttachmentList",
		"metadata": map[string]string{"continue": token}, "items": items,
	})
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
	brain := testAttachmentBrain(t, evidence, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != attachmentPath+"/"+name {
			t.Errorf("expected a direct GET, got %s %s", r.Method, r.URL.Path)
			writeStatus(w, http.StatusBadRequest, metav1.StatusReasonBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(testAttachment(name, "disk", "storage.example", "node-a"))
	})
	keys, err := brain.Related(t.Context(), relatedKey(pod))
	if err != nil || len(keys) != 2 || keys[0].UID != "pv-uid" || keys[1].Name != name {
		t.Fatalf("discovery lost the deleted binding: %+v, %v", keys, err)
	}
}

func TestAttachmentFallback(t *testing.T) {
	name := standardAttachmentName("volume-a", "node-a")
	for _, test := range []struct {
		name, mode      string
		found, optional bool
		emptyList       bool
		forbidden       bool
		wantList        int32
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
			var lists, gets atomic.Int32
			brain := testAttachmentBrain(t, records{}, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case attachmentPath + "/" + name:
					gets.Add(1)
					if !test.found {
						writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound)
						return
					}
					_ = json.NewEncoder(w).Encode(testAttachment(name, "disk", "storage.example", "node-a"))
				case "/api/v1alpha1/objects":
					driver := testResource(driverKind, "", "storage.example", "driver-id", map[string]any{"attachRequired": !test.optional})
					_ = json.NewEncoder(w).Encode([]*unstructured.Unstructured{driver})
				case attachmentPath:
					lists.Add(1)
					if r.URL.Query().Get("limit") != "250" {
						t.Errorf("expected page size 250, got %s", r.URL.RawQuery)
					}
					if test.forbidden {
						writeStatus(w, http.StatusForbidden, metav1.StatusReasonForbidden)
						return
					}
					if test.emptyList {
						writeAttachmentList(w, "")
						return
					}
					items := []*unstructured.Unstructured{
						testAttachment("other-node", "disk", "storage.example", "node-b"),
						testAttachment("custom", "disk", "storage.example", "node-a"),
						testAttachment("wrong-driver", "disk", "other.example", "node-a"),
						testAttachment("wrong-pv", "other-disk", "storage.example", "node-a"),
					}
					if test.found {
						items = append(items, testAttachment(name, "disk", "storage.example", "node-a"))
					}
					writeAttachmentList(w, "", items...)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					writeStatus(w, http.StatusBadRequest, metav1.StatusReasonBadRequest)
				}
			})
			pv := testResource(pvKind, "", "disk", "pv-id", map[string]any{
				"csi":         map[string]any{"driver": "storage.example", "volumeHandle": "volume-a"},
				"accessModes": []any{test.mode},
			})
			keys, err := brain.ForDiscoveryPass().(*discoveryPass).attachment(t.Context(), pv, "node-a")
			if apierrors.IsForbidden(err) != test.forbidden || (!test.forbidden && err != nil) {
				t.Fatalf("unexpected error: %v", err)
			}
			var names []string
			for _, key := range keys {
				names = append(names, key.Name)
			}
			if !slices.Equal(names, test.want) || gets.Load() != 1 || lists.Load() != test.wantList {
				t.Fatalf("attachments=%v, GETs=%d, LISTs=%d, want %v, 1, %d", names, gets.Load(), lists.Load(), test.want, test.wantList)
			}
		})
	}
}

func TestAttachmentListIsPagedAndSharedPerPass(t *testing.T) {
	var scans, pages atomic.Int32
	brain := testAttachmentBrain(t, records{}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, attachmentPath+"/"):
			writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound)
		case r.URL.Path == "/api/v1alpha1/objects":
			_, _ = fmt.Fprint(w, "[]")
		case r.URL.Path == attachmentPath:
			pages.Add(1)
			if r.URL.Query().Get("limit") != "250" {
				t.Errorf("unexpected list request: %s", r.URL.RawQuery)
			}
			switch token := r.URL.Query().Get("continue"); token {
			case "":
				scans.Add(1)
				writeAttachmentList(w, "page-two", testAttachment("first", "disk-a", "storage.example", "node-a"))
			case "page-two":
				writeAttachmentList(w, "", testAttachment("second", "disk-b", "storage.example", "node-b"))
			default:
				t.Errorf("unexpected continue token %q", token)
				writeStatus(w, http.StatusBadRequest, metav1.StatusReasonBadRequest)
			}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			writeStatus(w, http.StatusBadRequest, metav1.StatusReasonBadRequest)
		}
	})
	for passNum := int32(1); passNum <= 2; passNum++ {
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
		if scans.Load() != passNum || pages.Load() != passNum*2 {
			t.Fatalf("pass %d encountered %d scans and %d pages", passNum, scans.Load(), pages.Load())
		}
	}
}
