package k8s

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
)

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
			if found && (obj.GetUID() != "uid-1" || obj.Object["data"] != nil) {
				t.Fatalf("GET exposed unexpected fields: %+v", obj)
			}
			if len(tracker.targets) != 0 || len(tracker.events) != 0 {
				t.Fatal("GET registered a watch or emitted an observation")
			}
		})
	}
}

func invalidReadIdentity(err error) bool {
	return err != nil && strings.Contains(err.Error(), "GET returned an invalid identity")
}

func TestListObjectsPublishesOnlyCompleteProjection(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("second_page_fails=%t", fail), func(t *testing.T) {
			var requests atomic.Int32
			tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
				requests.Add(1)
				q := req.URL.Query()
				if req.Method != http.MethodGet || req.URL.Path != "/api/v1/namespaces/work/persistentvolumeclaims" || q.Get("limit") != "250" || q.Has("watch") || q.Has("fieldSelector") {
					t.Errorf("unexpected LIST request: %s %s", req.Method, req.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				switch q.Get("continue") {
				case "":
					_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"2","continue":"next"},"items":[%s]}`, claim)
				case "next":
					if fail {
						w.WriteHeader(http.StatusGone)
						_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Expired","code":410}`)
						return
					}
					second := strings.Replace(claim, `"name":"disk","uid":"uid-1"`, `"name":"second","uid":"uid-2"`, 1)
					_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"2"},"items":[%s]}`, second)
				default:
					t.Errorf("unexpected continue token: %s", req.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			tracker.projector = testProjector{}
			objects, err := tracker.ListObjects(t.Context(), claimKind, "work")
			if fail {
				if !apierrors.IsResourceExpired(err) || objects != nil {
					t.Fatalf("LIST exposed an incomplete result: %+v, %v", objects, err)
				}
			} else if err != nil || len(objects) != 2 || objects[0].GetName() != "disk" || objects[1].GetName() != "second" || objects[0].Object["data"] != nil || objects[1].Object["data"] != nil {
				t.Fatalf("unexpected projected list: %+v, %v", objects, err)
			}
			if requests.Load() != 2 || len(tracker.targets) != 0 || len(tracker.events) != 0 {
				t.Fatalf("LIST made %d requests or altered tracker state", requests.Load())
			}
		})
	}
}
