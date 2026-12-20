package k8s

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestBrainTracksSessionEventsBeforeRootArrives(t *testing.T) {
	var namespaceReads atomic.Int32
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}}
		if strings.HasSuffix(r.URL.Path, "/namespaces/work") {
			if namespaceReads.Add(1) == 1 {
				response.StatusCode = http.StatusNotFound
				response.Body = io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","details":{"name":"work"},"code":404}`))
			} else {
				response.Body = io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"work","uid":"ns-uid","resourceVersion":"2","labels":{"storage-cert.openshift.io/execution-id":"exec"}}}`))
			}
			return response, nil
		}
		if r.URL.Query().Get("watch") == "true" {
			reader, writer := io.Pipe()
			go func() {
				_, _ = io.WriteString(writer, `{"type":"ADDED","object":{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"created","namespace":"work","uid":"cm-uid","resourceVersion":"2"}}}`+"\n")
				_, _ = io.WriteString(writer, `{"type":"DELETED","object":{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"created","namespace":"work","uid":"cm-uid","resourceVersion":"3"}}}`+"\n")
				<-r.Context().Done()
				_ = writer.Close()
			}()
			response.Body = reader
			return response, nil
		}
		response.Body = io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"ConfigMapList","metadata":{"resourceVersion":"1"},"items":[]}`))
		return response, nil
	})
	client, err := dynamic.NewForConfig(&rest.Config{Host: "https://kubernetes.invalid", Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	tracker := &Tracker{client: client, collections: []Collection{
		{Kind: namespaceKind, Resource: "namespaces"},
		{Kind: corev1.SchemeGroupVersion.WithKind("ConfigMap"), Resource: "configmaps", Namespaced: true},
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	execution, err := BeginExecution(ctx, tracker, "exec", []string{"work"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()
	for {
		inventory := execution.Inventory()
		states := make(map[types.UID]bool)
		for _, record := range inventory.History {
			states[types.UID(record.UID)] = record.DeleteObserved
		}
		if len(states) == 2 && !states["ns-uid"] && states["cm-uid"] {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("inventory did not catch root and deleted child: %+v", inventory)
		case <-time.After(20 * time.Millisecond):
		}
	}
}
