package k8s

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

var claimKind = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}

const claim = `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"disk","uid":"uid-1","namespace":"work","resourceVersion":"2"},"data":{"other":"discarded"}}`

func fixtureTracker(t *testing.T, handler http.HandlerFunc) *K8sTracker {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return NewTracker(client, nil, RESTMapper(), nil)
}

func TestWatchResumesStartingCursorBeforeFirstEvent(t *testing.T) {
	var lists, opens atomic.Int32
	reconnected := make(chan struct{})
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		query := req.URL.Query()
		if query.Get("watch") != "true" {
			lists.Add(1)
			if query.Get("limit") != "1" {
				t.Errorf("startup LIST not limited: %s", req.URL)
			}
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"NamespaceList","metadata":{"resourceVersion":"21"},"items":[]}`)
			return
		}
		if query.Get("resourceVersion") != "21" || query.Has("sendInitialEvents") {
			t.Errorf("unexpected watch options: %s", req.URL)
		}
		w.(http.Flusher).Flush()
		switch opens.Add(1) {
		case 1:
			return
		case 2:
			close(reconnected)
		}
		<-req.Context().Done()
	})
	if err := tracker.Start(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	defer tracker.Close()
	select {
	case <-reconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not reconnect")
	}
	if lists.Load() != 1 {
		t.Fatalf("reconnect made %d LIST requests", lists.Load())
	}
}

func TestWatchStartupRequiresOpenStream(t *testing.T) {
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Query().Get("watch") == "true" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`)
			return
		}
		_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"NamespaceList","metadata":{"resourceVersion":"8"},"items":[]}`)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := tracker.Start(ctx, nil); err == nil {
		t.Fatal("startup succeeded without an open watch")
	}
}
