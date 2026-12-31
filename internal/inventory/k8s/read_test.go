package k8s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type discoveryPassFunc func(context.Context, K8sKey) (DiscoveryResult, error)

func (f discoveryPassFunc) Related(ctx context.Context, key K8sKey) (DiscoveryResult, error) {
	return f(ctx, key)
}

func TestDiscoveryAppliesTheVerifiedRead(t *testing.T) {
	var requests atomic.Int32
	tracker := fixtureTracker(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		metadata := `"resourceVersion":"10","finalizers":["test/verified"]`
		if requests.Add(1) == 2 {
			metadata = `"resourceVersion":"11","finalizers":["test/later"]`
		}
		_, _ = io.WriteString(w, strings.Replace(claim, `"resourceVersion":"2"`, metadata, 1))
	})
	tracker.projector = testProjector{}
	target := K8sKey{GVK: claimKind, Namespace: "work", Name: "disk", UID: "uid-1"}
	unresolved := errors.New("another relationship was unresolved")
	pass := discoveryPassFunc(func(ctx context.Context, _ K8sKey) (DiscoveryResult, error) {
		verified, found, err := tracker.GetObject(ctx, target)
		if err != nil || !found {
			t.Fatalf("verified read: found=%t, error=%v", found, err)
		}
		if _, found, err := tracker.GetObject(ctx, target); err != nil || !found {
			t.Fatalf("later read: found=%t, error=%v", found, err)
		}
		return DiscoveryResult{Targets: []*DiscoveryObject{verified}}, unresolved
	})
	e := &ExecutionInventory{ctx: t.Context()}
	source := K8sKey{GVK: claimKind, Namespace: "work", Name: "source", UID: "source-uid"}
	result := e.discoverJob(inventoryJob{jobKey: jobKey{kind: jobDiscover, key: source}}, pass)
	if !errors.Is(result.err, unresolved) {
		t.Fatalf("expected the unresolved relationship error, got %v", result.err)
	}
	loop := ledgerLoop()
	loop.apply(result)
	record := loop.ledger.resources[target]
	if !record.owned || record.resourceVersion != "10" || !slices.Equal(record.item.Diagnostics, []string{"test/verified"}) {
		t.Fatalf("ledger did not record the verified observation: %+v", record)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("expected exactly two reads, got %d", got)
	}
}

func TestPodDiscoveryRetainsEvidenceAcrossMetadataUpdatesAndDeletion(t *testing.T) {
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/v1/namespaces/work/pods/app" {
			t.Errorf("unexpected read: %s", req.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"app","namespace":"work","uid":"pod-uid","resourceVersion":"11"},"field":"pod-relationship"}`)
	})
	tracker.projector = testProjector{}
	pod := K8sKey{GVK: schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, Namespace: "work", Name: "app", UID: "pod-uid"}
	pass := discoveryPassFunc(func(ctx context.Context, key K8sKey) (DiscoveryResult, error) {
		source, found, err := tracker.GetObject(ctx, key)
		if !found || err != nil {
			t.Fatalf("source read: found=%t, error=%v", found, err)
		}
		return DiscoveryResult{Source: source}, errors.New("claim not yet resolved")
	})
	e := &ExecutionInventory{ctx: t.Context()}

	for _, deletionFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("deletion first=%t", deletionFirst), func(t *testing.T) {
			loop := ledgerLoop()
			metadata := observation{item: core.Item[K8sKey]{Key: pod}, created: loop.cutoff, resourceVersion: "10"}
			loop.observe(metadata, false)
			job := loop.nextJob(jobKey{kind: jobDiscover, key: pod})
			result := e.discoverJob(job, pass)
			if !deletionFirst {
				loop.apply(result)
				metadata.resourceVersion = "12"
				loop.observe(metadata, false)
			}
			metadata.item.State = core.StateDeleted
			metadata.resourceVersion = "13"
			loop.observe(metadata, false)
			if deletionFirst {
				loop.apply(result)
			}
			record := loop.ledger.resources[pod]
			if record.item.State != core.StateDeleted || record.resourceVersion != "13" {
				t.Fatalf("source evidence overwrote lifecycle state: %+v", record)
			}
			evidence := record.discoveryEvidence()
			if evidence.Relationship == nil || evidence.Relationship.Object["field"] != "pod-relationship" {
				t.Fatalf("ledger lost the Pod relationship evidence: %+v", evidence)
			}
			replacement := metadata
			replacement.item.Key.UID = "replacement"
			replacement.item.State = core.StateActive
			replacement.resourceVersion = "14"
			loop.observe(replacement, false)
			if loop.ledger.resources[replacement.item.Key].evidence.Relationship != nil {
				t.Fatal("the replacement Pod inherited the previous UID's evidence")
			}
		})
	}
}

func TestGetObjectReturnsOnlyVerifiedProjection(t *testing.T) {
	const missing = `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404,"details":{"name":"disk"}}`
	const forbidden = `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`
	for _, test := range []struct {
		name, body string
		status     int
		uid        types.UID
		project    bool
		found      bool
		checkError func(error) bool
	}{
		{name: "projected", body: claim, status: http.StatusOK, uid: "uid-1", project: true, found: true},
		{name: "deleted or absent", body: missing, status: http.StatusNotFound, project: true},
		{name: "UID replaced", body: claim, status: http.StatusOK, uid: "previous-uid", project: true},
		{name: "forbidden", body: forbidden, status: http.StatusForbidden, project: true, checkError: apierrors.IsForbidden},
		{name: "missing API endpoint", body: strings.Replace(missing, `,"details":{"name":"disk"}`, "", 1), status: http.StatusNotFound, project: true, checkError: apierrors.IsNotFound},
		{name: "malformed", body: `{"kind":`, status: http.StatusOK, project: true, checkError: func(err error) bool { return err != nil }},
		{name: "wrong kind", body: strings.Replace(claim, "PersistentVolumeClaim", "Pod", 1), status: http.StatusOK, project: true, checkError: invalidReadIdentity},
		{name: "wrong name", body: strings.Replace(claim, `"name":"disk"`, `"name":"other"`, 1), status: http.StatusOK, project: true, checkError: invalidReadIdentity},
		{name: "wrong namespace", body: strings.Replace(claim, `"namespace":"work"`, `"namespace":"other"`, 1), status: http.StatusOK, project: true, checkError: invalidReadIdentity},
		{name: "missing UID", body: strings.Replace(claim, `,"uid":"uid-1"`, "", 1), status: http.StatusOK, project: true, checkError: invalidReadIdentity},
		{name: "unprojectable", body: claim, status: http.StatusOK, checkError: func(err error) bool { return errors.Is(err, ErrUnprojectableObject) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodGet || req.URL.Path != "/api/v1/namespaces/work/persistentvolumeclaims/disk" || req.URL.RawQuery != "" {
					t.Errorf("unexpected request: %s %s", req.Method, req.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			})
			if test.project {
				tracker.projector = testProjector{}
			}
			obj, found, err := tracker.GetObject(t.Context(), K8sKey{GVK: claimKind, Namespace: "work", Name: "disk", UID: test.uid})
			if found != test.found || (obj != nil) != found || (test.checkError == nil && err != nil) || (test.checkError != nil && !test.checkError(err)) {
				t.Fatalf("GET returned object=%+v, found=%t, error=%v", obj, found, err)
			}
			if found && (obj.Key().UID != "uid-1" || obj.Relationship.Object["data"] != nil) {
				t.Fatalf("GET exposed unexpected fields: %+v", obj)
			}
			if len(tracker.streams) != 0 {
				t.Fatal("GET registered a watch or emitted an observation")
			}
		})
	}
}

func invalidReadIdentity(err error) bool {
	return err != nil && strings.Contains(err.Error(), "GET returned an invalid identity")
}
