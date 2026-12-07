package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

func eventually(t *testing.T, ctx context.Context, observe func() bool) {
	t.Helper()
	for !observe() {
		select {
		case <-ctx.Done():
			t.Fatal("timed out waiting for expected inventory")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func TestWatchRecovery(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, handshake := range []bool{false, true} {
		t.Run(fmt.Sprintf("http410_%t", handshake), func(t *testing.T) { testTransportRecovery(t, handshake) })
	}
}

func testTransportRecovery(t *testing.T, handshake bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ns := corev1.SchemeGroupVersion.WithKind("Namespace")
	object := func(name, version string) map[string]any {
		o := fixtureObject(ns, name)
		o.SetResourceVersion(version)
		data, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	var mu sync.Mutex
	lists := 0
	watches := 0
	relistStarted := make(chan struct{})
	resumeRelist := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		mu.Lock()
		if q.Get("watch") == "" {
			lists++
			count := lists
			mu.Unlock()
			rv := "10"
			items := []map[string]any{object("old", "2")}
			token := ""
			switch count {
			case 1:
				token = "next"
			case 2:
				if q.Get("continue") != "next" {
					t.Error("missing pagination token")
				}
				items = nil
			default:
				rv = "20"
				if count == 3 {
					close(relistStarted)
					select {
					case <-resumeRelist:
					case <-r.Context().Done():
						return
					}
				}
			}
			if items == nil {
				items = []map[string]any{}
			}
			for _, item := range items {
				delete(item, "kind")
				delete(item, "apiVersion")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "NamespaceList", "apiVersion": "v1", "metadata": map[string]string{"resourceVersion": rv, "continue": token}, "items": items})
			return
		}
		watches++
		count := watches
		mu.Unlock()
		send := func(event string, obj any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"type": event, "object": obj})
			w.(http.Flusher).Flush()
		}
		switch count {
		case 1:
			if q.Get("resourceVersion") != "10" {
				t.Error("watch did not start at list RV")
			}
			send("ADDED", object("short-lived", "11"))
			send("DELETED", object("short-lived", "12"))
			send("ADDED", object("owned", "13"))
			send("BOOKMARK", map[string]any{"kind": "Namespace", "apiVersion": "v1", "metadata": map[string]string{"resourceVersion": "14"}})
		case 2:
			if q.Get("resourceVersion") != "14" {
				t.Error("watch did not resume at bookmark")
			}
			expired := map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "Expired", "code": 410}
			if handshake {
				w.WriteHeader(http.StatusGone)
				_ = json.NewEncoder(w).Encode(expired)
				return
			}
			send("ERROR", expired)
		default:
			if q.Get("resourceVersion") != "20" {
				t.Error("watch did not resume after relist")
			}
			<-r.Context().Done()
		}
	}))
	defer server.Close()
	config := filepath.Join(t.TempDir(), "config")
	data := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster: {server: %s}\ncontexts:\n- name: test\n  context: {cluster: test, user: test}\ncurrent-context: test\nusers:\n- name: test\n  user: {}\n", server.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if handshake {
		t.Setenv("KUBECONFIG", config)
		config = ""
	}
	o, err := Start(ctx, config, "attempt-1", []Collection{{Kind: ns, Resource: "namespaces"}})
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	select {
	case <-relistStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	during, err := o.BeginExecution("during-relist")
	if err != nil {
		t.Fatal(err)
	}
	close(resumeRelist)
	eventually(t, ctx, func() bool {
		s := o.Inventory()
		mu.Lock()
		resumed := watches >= 3
		mu.Unlock()
		return resumed && len(s.History) == 2 && s.History[0].UID == types.UID("Namespace-owned") && s.History[1].UID == types.UID("Namespace-short-lived") && len(s.Survivors) == 0 && len(s.Gaps) == 1
	})
	if gaps := during.Inventory().Gaps; len(gaps) != 1 {
		t.Fatalf("execution that started during the relist has gaps %v", gaps)
	}
	after, err := o.BeginExecution("after-relist")
	if err != nil {
		t.Fatal(err)
	}
	if s := after.Inventory(); len(s.Gaps) != 0 || len(s.History) != 0 {
		t.Fatalf("execution after recovery started with %+v", s)
	}
}

func TestObserverRecoversAfterInitialListFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var mu sync.Mutex
	lists := 0
	resume := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") == "true" {
			<-r.Context().Done()
			return
		}
		mu.Lock()
		lists++
		count := lists
		mu.Unlock()
		if count == 1 {
			http.Error(w, "initial list unavailable", http.StatusForbidden)
			return
		}
		select {
		case <-resume:
		case <-r.Context().Done():
			return
		}
		obj := fixtureObject(namespaceKind, "a")
		obj.SetLabels(map[string]string{ExecutionLabel: "attempt-1"})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"apiVersion": "v1", "kind": "NamespaceList",
			"metadata": map[string]string{"resourceVersion": "10"}, "items": []apiObject{obj},
		})
	}))
	defer server.Close()
	config := filepath.Join(t.TempDir(), "config")
	data := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster: {server: %s}\ncontexts:\n- name: test\n  context: {cluster: test, user: test}\ncurrent-context: test\nusers:\n- name: test\n  user: {}\n", server.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	observer, err := Start(ctx, config, "attempt-1", []Collection{{Kind: namespaceKind, Resource: "namespaces"}})
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	close(resume)
	eventually(t, ctx, func() bool {
		inv := observer.Inventory()
		return slices.Equal(uids(inv.Survivors), []string{"Namespace-a"}) && len(inv.Gaps) != 0
	})
}

func TestObserverRelistsAfterInvalidWatchEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var mu sync.Mutex
	lists := 0
	watches := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		if r.URL.Query().Get("watch") != "true" {
			lists++
			count := lists
			mu.Unlock()
			items := []apiObject{}
			if count > 1 {
				obj := fixtureObject(namespaceKind, "a")
				obj.SetLabels(map[string]string{ExecutionLabel: "attempt-1"})
				items = append(items, obj)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiVersion": "v1", "kind": "NamespaceList",
				"metadata": map[string]string{"resourceVersion": fmt.Sprint(count + 10)}, "items": items,
			})
			return
		}
		watches++
		count := watches
		mu.Unlock()
		if count == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "ADDED", "object": map[string]any{
				"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]string{"name": "missing-uid", "resourceVersion": "12"},
			}})
			w.(http.Flusher).Flush()
			return
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	config := filepath.Join(t.TempDir(), "config")
	data := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster: {server: %s}\ncontexts:\n- name: test\n  context: {cluster: test, user: test}\ncurrent-context: test\nusers:\n- name: test\n  user: {}\n", server.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	observer, err := Start(ctx, config, "attempt-1", []Collection{{Kind: namespaceKind, Resource: "namespaces"}})
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	eventually(t, ctx, func() bool {
		inv := observer.Inventory()
		return slices.Equal(uids(inv.Survivors), []string{"Namespace-a"}) && len(inv.Gaps) != 0
	})
	mu.Lock()
	defer mu.Unlock()
	if lists < 2 {
		t.Fatalf("expected a recovery LIST, got %d", lists)
	}
}
