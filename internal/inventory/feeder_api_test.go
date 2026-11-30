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
	"strconv"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
)

type watchRequests struct{ lists, watches, closed int }

// FeederTestAPI serves the creation fixture through Kubernetes LIST and WATCH endpoints.
type FeederTestAPI struct {
	mu sync.Mutex
	apiFixture
	changed       chan struct{}
	requests      map[schema.GroupVersionKind]watchRequests
	expireThrough map[schema.GroupVersionKind]int
	collections   []Collection
	kubeconfig    string
}

func NewFeederTestAPI(t *testing.T, kinds ...schema.GroupVersionKind) *FeederTestAPI {
	t.Helper()
	f := &FeederTestAPI{changed: make(chan struct{}), apiFixture: apiFixture{version: 1}, requests: make(map[schema.GroupVersionKind]watchRequests), expireThrough: make(map[schema.GroupVersionKind]int)}
	mux := http.NewServeMux()
	for _, kind := range kinds {
		resource, _ := meta.UnsafeGuessKindToResource(kind)
		prefix := "/apis/"
		if kind.Group == "" {
			prefix = "/api/"
		}
		mux.HandleFunc(prefix+kind.GroupVersion().String()+"/"+resource.Resource, func(w http.ResponseWriter, r *http.Request) { f.serve(kind, w, r) })
		f.collections = append(f.collections, Collection{Kind: kind, Resource: resource.Resource})
	}
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	f.kubeconfig = filepath.Join(t.TempDir(), "kubeconfig")
	config := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: fixture\n  cluster: {server: %s}\ncontexts:\n- name: fixture\n  context: {cluster: fixture, user: fixture}\ncurrent-context: fixture\nusers:\n- name: fixture\n  user: {}\n", server.URL)
	if err := os.WriteFile(f.kubeconfig, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *FeederTestAPI) Publish(t *testing.T, event watch.EventType, obj apiObject) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publish(t, event, obj)
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *FeederTestAPI) Start(t *testing.T, id string) *Observer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	o, err := Start(ctx, f.kubeconfig, id, f.collections)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.Close)
	return o
}

// CheckContinuousWatches verifies the server has seen one uninterrupted stream per kind.
func (f *FeederTestAPI) CheckContinuousWatches(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.collections {
		n := f.requests[c.Kind]
		if n.lists != 1 || n.watches != 1 || n.closed != 0 {
			t.Errorf("%s: lists=%d, watches=%d, closed=%d", c.Kind, n.lists, n.watches, n.closed)
		}
	}
}

func (f *FeederTestAPI) ExpireWatchAndWait(t *testing.T, kind schema.GroupVersionKind) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f.mu.Lock()
	last := f.requests[kind].watches
	if last == 0 {
		f.mu.Unlock()
		t.Fatal("no active watch to expire", kind)
	}
	f.expireThrough[kind] = last
	close(f.changed)
	f.changed = make(chan struct{})
	f.mu.Unlock()
	eventually(t, ctx, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.requests[kind].watches > last
	})
}

func (f *FeederTestAPI) serve(kind schema.GroupVersionKind, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	if r.URL.Query().Get("watch") != "true" {
		f.mu.Lock()
		defer f.mu.Unlock()
		n := f.requests[kind]
		n.lists++
		f.requests[kind] = n
		list := metav1.List{TypeMeta: metav1.TypeMeta{APIVersion: kind.GroupVersion().String(), Kind: kind.Kind + "List"}, ListMeta: metav1.ListMeta{ResourceVersion: strconv.Itoa(f.version)}, Items: []runtime.RawExtension{}}
		for _, obj := range f.live {
			if obj.GetObjectKind().GroupVersionKind() == kind {
				list.Items = append(list.Items, runtime.RawExtension{Object: obj})
			}
		}
		_ = enc.Encode(list)
		return
	}
	f.mu.Lock()
	n := f.requests[kind]
	n.watches++
	f.requests[kind] = n
	f.mu.Unlock()
	defer func() { f.mu.Lock(); defer f.mu.Unlock(); n := f.requests[kind]; n.closed++; f.requests[kind] = n }()
	version, err := strconv.Atoi(r.URL.Query().Get("resourceVersion"))
	if err != nil {
		http.Error(w, "invalid resourceVersion", 400)
		return
	}
	for {
		f.mu.Lock()
		if n.watches <= f.expireThrough[kind] {
			f.mu.Unlock()
			status := apierrors.NewResourceExpired("fixture watch expired").ErrStatus
			status.SetGroupVersionKind(metav1.Unversioned.WithKind("Status"))
			_ = enc.Encode(metav1.WatchEvent{Type: string(watch.Error), Object: runtime.RawExtension{Object: &status}})
			return
		}
		// Fixture RV 1 precedes the first event, whose RV is 2.
		if version < 1 || version > f.version {
			f.mu.Unlock()
			http.Error(w, "unknown resourceVersion", 400)
			return
		}
		events := slices.Clone(f.events[version-1:])
		version = f.version
		changed := f.changed
		f.mu.Unlock()
		for _, event := range events {
			if event.Object.GetObjectKind().GroupVersionKind() == kind {
				if err := enc.Encode(metav1.WatchEvent{Type: string(event.Type), Object: runtime.RawExtension{Object: event.Object}}); err != nil {
					return
				}
			}
		}
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		}
	}
}

func (f *FeederTestAPI) Kubeconfig() string { return f.kubeconfig }

func (f *FeederTestAPI) CheckSharedWatches(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.collections {
		if n := f.requests[c.Kind]; n.watches != f.expireThrough[c.Kind]+1 {
			t.Errorf("%s opened %d watches", c.Kind, n.watches)
		}
	}
}
