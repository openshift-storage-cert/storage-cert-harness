package k8s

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

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

type watchRequests struct{ lists, watches, closed int }

// TrackerTestAPI serves the creation fixture through Kubernetes LIST and WATCH endpoints.
type TrackerTestAPI struct {
	mu       sync.Mutex
	reads    map[string]int
	unscoped int
	apiFixture
	changed  chan struct{}
	requests map[schema.GroupVersionKind]watchRequests

	failedGets  map[schema.GroupVersionKind]map[string]bool
	collections []Collection
	scopes      map[schema.GroupVersionKind]bool
	kubeconfig  string
}

func NewTrackerTestAPI(t *testing.T, kinds ...schema.GroupVersionKind) *TrackerTestAPI {
	t.Helper()
	f := &TrackerTestAPI{reads: map[string]int{}, changed: make(chan struct{}), apiFixture: apiFixture{version: 1}, requests: make(map[schema.GroupVersionKind]watchRequests), failedGets: make(map[schema.GroupVersionKind]map[string]bool), scopes: make(map[schema.GroupVersionKind]bool)}
	for _, collection := range WorkloadCollections() {
		f.scopes[collection.Kind] = collection.Namespaced
	}
	mux := http.NewServeMux()
	resources := map[schema.GroupVersion]*metav1.APIResourceList{}
	for _, kind := range kinds {
		resource, _ := meta.UnsafeGuessKindToResource(kind)
		prefix := "/apis/"
		if kind.Group == "" {
			prefix = "/api/"
		}
		gv := kind.GroupVersion()
		if resources[gv] == nil {
			resources[gv] = &metav1.APIResourceList{GroupVersion: gv.String()}
		}
		resources[gv].APIResources = append(resources[gv].APIResources, metav1.APIResource{Name: resource.Resource, Kind: kind.Kind, Namespaced: f.scopes[kind]})
		base := prefix + gv.String()
		handler := func(w http.ResponseWriter, r *http.Request) { f.serve(kind, w, r) }
		mux.HandleFunc(base+"/"+resource.Resource, handler)
		path := base + "/" + resource.Resource + "/{name}"
		if f.scopes[kind] {
			mux.HandleFunc(base+"/namespaces/{ns}/"+resource.Resource, handler)
			path = base + "/namespaces/{ns}/" + resource.Resource + "/{name}"
		}
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if f.failedGets[kind][r.PathValue("name")] {
				status := apierrors.NewForbidden(resource.GroupResource(), r.PathValue("name"), fmt.Errorf("fixture lookup denied")).ErrStatus
				status.SetGroupVersionKind(metav1.Unversioned.WithKind("Status"))
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(status)
				return
			}
			for _, raw := range f.live {
				obj := raw.(apiObject)
				if obj.GetObjectKind().GroupVersionKind() == kind && obj.GetName() == r.PathValue("name") && obj.GetNamespace() == r.PathValue("ns") {
					f.reads[string(obj.GetUID())]++
					_ = json.NewEncoder(w).Encode(obj)
					return
				}
			}
			status := apierrors.NewNotFound(resource.GroupResource(), r.PathValue("name")).ErrStatus
			status.SetGroupVersionKind(metav1.Unversioned.WithKind("Status"))
			w.WriteHeader(404)
			_ = json.NewEncoder(w).Encode(status)
		})
		f.collections = append(f.collections, Collection{Kind: kind, Resource: resource.Resource, Namespaced: f.scopes[kind]})
	}
	serveDiscovery(mux, resources)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	f.kubeconfig = filepath.Join(t.TempDir(), "kubeconfig")
	config := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: fixture\n  cluster: {server: %s}\ncontexts:\n- name: fixture\n  context: {cluster: fixture, user: fixture}\ncurrent-context: fixture\nusers:\n- name: fixture\n  user: {}\n", server.URL)
	if err := os.WriteFile(f.kubeconfig, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *TrackerTestAPI) FailNamedGet(kind schema.GroupVersionKind, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failedGets[kind] == nil {
		f.failedGets[kind] = make(map[string]bool)
	}
	f.failedGets[kind][name] = true
}

func (f *TrackerTestAPI) Publish(t *testing.T, event watch.EventType, obj apiObject) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publish(t, event, obj)
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *TrackerTestAPI) NewTracker(t *testing.T) *Tracker {
	t.Helper()
	tracker, err := NewTracker(f.kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = f.collections
	return tracker
}

func (tr *Tracker) StartAttempt(t *testing.T, id string, names ...string) *ExecutionInventory {
	t.Helper()
	execution, err := BeginExecution(t.Context(), tr, id, names, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(execution.Close)
	return execution
}

// Supply the named targets that discovery would request in a live run.
func (e *ExecutionInventory) TrackFixture(t *testing.T, obj apiObject) {
	t.Helper()
	target := fixtureRef(obj)
	target.UID = ""
	requestDiscoveryLookup(t, e.coordinator.session, target)
}

func requestDiscoveryLookup(t *testing.T, session KubernetesSession, target core.Resource) {
	t.Helper()
	kind, err := session.ResolveKind(target)
	if err != nil {
		t.Fatal(err)
	}
	session.Request(TrackedLookup{Kind: kind, Namespace: target.Namespace, Name: target.Name, ExpectedUID: types.UID(target.UID), discovered: true})
}

// Each session opens one continuous watch per namespaced kind in each workload namespace.
func (f *TrackerTestAPI) CheckContinuousWatches(t *testing.T, namespaces int) {
	t.Helper()
	f.CheckScopedRequests(t)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.collections {
		if !c.Namespaced {
			continue
		}
		n := f.requests[c.Kind]
		if n.lists != namespaces || n.watches != namespaces || n.closed != 0 {
			t.Errorf("%s: lists=%d, watches=%d, closed=%d, want %d live streams", c.Kind, n.lists, n.watches, n.closed, namespaces)
		}
	}
}

func (f *TrackerTestAPI) serve(kind schema.GroupVersionKind, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	selector, err := labels.Parse(r.URL.Query().Get("labelSelector"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	fieldSelector, err := fields.ParseSelector(r.URL.Query().Get("fieldSelector"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_, named := fieldSelector.RequiresExactMatch("metadata.name")
	matches := func(raw runtime.Object) bool {
		obj := raw.(apiObject)
		return fieldSelector.Matches(fields.Set{"metadata.name": obj.GetName()}) && selector.Matches(labels.Set(obj.GetLabels())) && obj.GetObjectKind().GroupVersionKind() == kind && (r.PathValue("ns") == "" || r.PathValue("ns") == obj.GetNamespace())
	}
	enc := json.NewEncoder(w)
	f.mu.Lock()
	if f.scopes[kind] && r.PathValue("ns") == "" && !named {
		f.unscoped++
	}
	if r.URL.Query().Get("watch") != "true" {
		defer f.mu.Unlock()
		if !named {
			n := f.requests[kind]
			n.lists++
			f.requests[kind] = n
		}
		list := metav1.List{TypeMeta: metav1.TypeMeta{APIVersion: kind.GroupVersion().String(), Kind: kind.Kind + "List"}, ListMeta: metav1.ListMeta{ResourceVersion: strconv.Itoa(f.version)}, Items: []runtime.RawExtension{}}
		for _, obj := range f.live {
			if matches(obj) {
				list.Items = append(list.Items, runtime.RawExtension{Object: obj})
			}
		}
		_ = enc.Encode(list)
		return
	}
	if !named {
		n := f.requests[kind]
		n.watches++
		f.requests[kind] = n
		defer func() { f.mu.Lock(); defer f.mu.Unlock(); n := f.requests[kind]; n.closed++; f.requests[kind] = n }()
	}
	f.mu.Unlock()
	version, err := strconv.Atoi(r.URL.Query().Get("resourceVersion"))
	if err != nil {
		http.Error(w, "invalid resourceVersion", 400)
		return
	}
	for {
		f.mu.Lock()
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
			if matches(event.Object) {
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

func (f *TrackerTestAPI) Kubeconfig() string { return f.kubeconfig }

func (f *TrackerTestAPI) CheckScopedRequests(t *testing.T, unrelated ...types.UID) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unscoped != 0 {
		t.Errorf("received %d unscoped namespaced LIST/WATCH requests", f.unscoped)
	}
	for _, uid := range unrelated {
		if n := f.reads[string(uid)]; n != 0 {
			t.Errorf("received %d named GETs for unrelated object %s", n, uid)
		}
	}
	for k, n := range f.requests {
		if !f.scopes[k] && (n.lists != 0 || n.watches != 0) {
			t.Errorf("unexpected cluster-wide request for %s: %+v", k, n)
		}
	}
}

func (f *TrackerTestAPI) WaitForRead(t *testing.T, uid string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	eventually(t, ctx, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.reads[uid] > 0 })
}

// serveDiscovery supplies the API metadata used by Korrel8r's Kubernetes client.
func serveDiscovery(mux *http.ServeMux, resources map[schema.GroupVersion]*metav1.APIResourceList) {
	serve := func(path string, value any) {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(value)
		})
	}
	groups := metav1.APIGroupList{}
	for gv, list := range resources {
		if gv.Group == "" {
			serve("/api/"+gv.Version, list)
			continue
		}
		v := metav1.GroupVersionForDiscovery{GroupVersion: gv.String(), Version: gv.Version}
		group := metav1.APIGroup{Name: gv.Group, Versions: []metav1.GroupVersionForDiscovery{v}, PreferredVersion: v}
		groups.Groups = append(groups.Groups, group)
		serve("/apis/"+gv.Group, group)
		serve("/apis/"+gv.String(), list)
	}
	serve("/api", metav1.APIVersions{Versions: []string{"v1"}})
	serve("/apis", groups)
}
