package discovery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type records map[k8s.K8sKey]k8s.Evidence

func (r records) Evidence(key k8s.K8sKey) (k8s.Evidence, bool) {
	evidence, ok := r[key]
	return evidence, ok
}

func (r records) FindEvidence(kind schema.GroupVersionKind, namespace, name string) []k8s.Evidence {
	var matches []k8s.Evidence
	for key, evidence := range r {
		if key.GVK == kind && key.Namespace == namespace && (name == "" || key.Name == name) {
			matches = append(matches, evidence)
		}
	}
	// Map iteration is random; the real reader is order-stable, so sort.
	slices.SortFunc(matches, func(a, b k8s.Evidence) int {
		return strings.Compare(a.Relationship.GetName(), b.Relationship.GetName())
	})
	return matches
}

type objectReadFixture struct {
	byName map[k8s.K8sKey]*unstructured.Unstructured
	gets   []k8s.K8sKey
}

func fixtureObjects(items ...*unstructured.Unstructured) *objectReadFixture {
	f := &objectReadFixture{byName: make(map[k8s.K8sKey]*unstructured.Unstructured)}
	for _, item := range items {
		key := relatedKey(item)
		key.UID = ""
		f.byName[key] = (RelationshipProjector{}).Project(item)
	}
	return f
}

func (f *objectReadFixture) GetObject(_ context.Context, key k8s.K8sKey) (*k8s.DiscoveryObject, bool, error) {
	f.gets = append(f.gets, key)
	uid := key.UID
	key.UID = ""
	item := f.byName[key]
	if item == nil || (uid != "" && item.GetUID() != uid) {
		return nil, false, nil
	}
	return &k8s.DiscoveryObject{Relationship: item}, true, nil
}

func TestBoundVerifiesBackReference(t *testing.T) {
	for _, sourceKind := range []schema.GroupVersionKind{claimKind, snapshotKind} {
		t.Run(sourceKind.Kind, func(t *testing.T) {
			source := testResource(sourceKind, "work", "disk", "source-uid", map[string]any{"volumeName": "target"})
			if sourceKind == snapshotKind {
				if err := unstructured.SetNestedField(source.Object, "target", "status", "boundVolumeSnapshotContentName"); err != nil {
					t.Fatal(err)
				}
			}
			key := relatedKey(source)
			r := relationFor(key, source)
			for _, tc := range []struct {
				name    string
				uid     string
				deleted bool
				missing bool
				want    bool
			}{
				{name: "live source with optional back-reference UID", want: true},
				{name: "deleted source with verified UID", uid: "source-uid", deleted: true, want: true},
				{name: "deleted source with missing UID", deleted: true},
				{name: "replacement source UID", uid: "replacement", deleted: true},
				{name: "target absent", missing: true, deleted: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					objects := fixtureObjects()
					if !tc.missing {
						target := testResource(r.kind, "", r.name, "target-uid", nil)
						ref := map[string]any{"name": key.Name, "namespace": key.Namespace, "uid": tc.uid}
						if err := unstructured.SetNestedMap(target.Object, ref, r.ref...); err != nil {
							t.Fatal(err)
						}
						objects = fixtureObjects(target)
					}
					brain := NewBrain(records{key: {Relationship: source, Deleted: tc.deleted}}, objects)
					result, err := brain.Pass().Related(t.Context(), key)
					got := result.Targets
					switch {
					case tc.want:
						if err != nil || len(got) != 1 || got[0].Key().UID != "target-uid" {
							t.Fatalf("expected the verified target, got %+v, %v", got, err)
						}
					case tc.missing:
						if err == nil || len(got) != 0 {
							t.Fatalf("expected an unresolved target, got %+v, %v", got, err)
						}
					default:
						if !errors.Is(err, errUnverifiedTarget) || len(got) != 0 {
							t.Fatalf("expected an unverified target, got %+v, %v", got, err)
						}
					}
					if want := (k8s.K8sKey{GVK: r.kind, Name: r.name}); len(objects.gets) != 1 || objects.gets[0] != want {
						t.Fatalf("expected a single read for %v, got %v", want, objects.gets)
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
			brain := NewBrain(evidence, fixtureObjects(target))
			got, err := brain.podVolume(t.Context(), "work", "claim")
			if uid == "live-uid" {
				if err != nil || got == nil || got.Key().UID != "pv-uid" {
					t.Fatalf("did not find the live claim's PV: %+v, %v", got, err)
				}
			} else if err == nil || got != nil {
				t.Fatalf("accepted a PV without the live claim UID: %+v, %v", got, err)
			}
		})
	}
}

func TestRelatedVerifiesStorageProfileOwner(t *testing.T) {
	class := testResource(classKind, "", "gold", "class-uid", nil)
	key := relatedKey(class)
	r := relationFor(key, class)
	for _, uid := range []types.UID{key.UID, "replacement"} {
		t.Run(string(uid), func(t *testing.T) {
			profile := testResource(r.kind, "", r.name, "profile-uid", nil)
			profile.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: class.GetAPIVersion(), Kind: class.GetKind(), Name: class.GetName(), UID: uid}})
			brain := NewBrain(records{key: {Relationship: class}}, fixtureObjects(profile))
			result, err := brain.Pass().Related(t.Context(), key)
			got := result.Targets
			if uid == key.UID {
				if err != nil || len(got) != 1 || got[0].Key() != relatedKey(profile) {
					t.Fatalf("expected the verified profile, got %+v, %v", got, err)
				}
			} else if !errors.Is(err, errUnverifiedTarget) || len(got) != 0 {
				t.Fatalf("accepted a profile owned by a replacement class: %+v, %v", got, err)
			}
		})
	}
}

func TestBoundVerifiesReplacementOfDeletedPV(t *testing.T) {
	claim := testResource(claimKind, "work", "claim", "claim-uid", map[string]any{"volumeName": "disk"})
	source := relatedKey(claim)
	for _, uid := range []string{"claim-uid", "another-claim"} {
		t.Run(uid, func(t *testing.T) {
			makePV := func(pv, claim string) *unstructured.Unstructured {
				return testResource(pvKind, "", "disk", pv, map[string]any{
					"claimRef": map[string]any{"name": "claim", "namespace": "work", "uid": claim},
				})
			}
			old := makePV("old-pv", "claim-uid")
			replacement := makePV("new-pv", uid)
			brain := NewBrain(records{source: {Relationship: claim}, relatedKey(old): {Relationship: old, Deleted: true}}, fixtureObjects(replacement))
			result, err := brain.Pass().Related(t.Context(), source)
			keys := result.Targets
			want := relatedKey(old)
			if uid == "claim-uid" {
				want = relatedKey(replacement)
			}
			if err != nil || len(keys) != 1 || keys[0].Key() != want {
				t.Fatalf("discovered %+v, %v, want %v", keys, err, want)
			}
		})
	}
}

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

func TestPodDiscoveryReturnsSourceAndResumesFromLedger(t *testing.T) {
	pod := testResource(podKind, "work", "app", "pod-uid", map[string]any{
		"nodeName": "node-a", "volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "claim"}}},
	})
	key := relatedKey(pod)
	evidence := records{key: {}}
	firstReads := fixtureObjects(pod)
	result, err := NewBrain(evidence, firstReads).Related(t.Context(), key)
	if err == nil || result.Source == nil || len(result.Targets) != 0 || !slices.Equal(firstReads.gets, []k8s.K8sKey{key}) {
		t.Fatalf("expected Pod evidence alongside unresolved claim, got %+v, %v", result, err)
	}

	evidence[key] = k8s.Evidence{Relationship: result.Source.Relationship, Deleted: true}
	claim := testResource(claimKind, "work", "claim", "claim-uid", map[string]any{"volumeName": "disk"})
	pv := testResource(pvKind, "", "disk", "pv-uid", map[string]any{
		"claimRef": map[string]any{"name": "claim", "namespace": "work", "uid": "claim-uid"},
		"csi":      map[string]any{"driver": "storage.example", "volumeHandle": "volume-a"},
	})
	evidence[relatedKey(claim)] = k8s.Evidence{Relationship: claim}
	nextReads := fixtureObjects(pv)
	result, err = NewBrain(evidence, nextReads).Related(t.Context(), key)
	if err != nil || len(result.Targets) != 1 || result.Targets[0].Key() != relatedKey(pv) {
		t.Fatalf("expected verified PV from saved Pod evidence, got %+v, %v", result, err)
	}
	if want := (k8s.K8sKey{GVK: pvKind, Name: pv.GetName()}); !slices.Equal(nextReads.gets, []k8s.K8sKey{want}) {
		t.Fatalf("expected only a PV GET after Pod deletion, got %v", nextReads.gets)
	}
}
