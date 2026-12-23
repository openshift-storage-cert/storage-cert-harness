package k8s

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

func TestDiscoverWorkloadKinds(t *testing.T) {
	missing := schema.FromAPIVersionAndKind("snapshot.kubevirt.io/v1beta1", "VirtualMachineSnapshot")
	for _, tc := range []struct {
		name, mode string
		wantKind   bool
		wantGap    bool
	}{
		{"kind missing", "missing", false, false},
		{"group missing", "notfound", false, false},
		{"discovery forbidden", "forbidden", true, true},
		{"malformed discovery", "malformed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			calls := map[string]int{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls[r.URL.Path]++
				mu.Unlock()
				gv := strings.TrimPrefix(r.URL.Path, "/apis/")
				if strings.HasPrefix(r.URL.Path, "/api/") {
					gv = strings.TrimPrefix(r.URL.Path, "/api/")
				}
				if gv == missing.GroupVersion().String() {
					switch tc.mode {
					case "notfound":
						http.Error(w, `{"kind":"Status","apiVersion":"v1","reason":"NotFound","code":404}`, http.StatusNotFound)
						return
					case "forbidden":
						http.Error(w, `{"kind":"Status","apiVersion":"v1","reason":"Forbidden","code":403}`, http.StatusForbidden)
						return
					case "malformed":
						_, _ = w.Write([]byte(`{"groupVersion":"snapshot.kubevirt.io/v1beta1"}`))
						return
					}
				}
				resources := []metav1.APIResource{}
				for _, kind := range workloadKinds() {
					if kind.GroupVersion().String() == gv && (tc.mode != "missing" || kind != missing) {
						resources = append(resources, metav1.APIResource{Name: strings.ToLower(kind.Kind) + "s", Kind: kind.Kind, Namespaced: true})
					}
				}
				_ = json.NewEncoder(w).Encode(metav1.APIResourceList{GroupVersion: gv, APIResources: resources})
			}))
			defer server.Close()
			var logs bytes.Buffer
			result, err := DiscoverWorkloadKinds(t.Context(), &rest.Config{Host: server.URL}, slog.New(slog.NewTextHandler(&logs, nil)))
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(result.Kinds, missing) != tc.wantKind || (len(result.Gaps) != 0) != tc.wantGap {
				t.Fatalf("unexpected discovery result: %+v", result)
			}
			if !tc.wantKind && !strings.Contains(logs.String(), "VirtualMachineSnapshot") {
				t.Fatalf("missing skip log: %s", logs.String())
			}
			mu.Lock()
			defer mu.Unlock()
			if calls["/apis/snapshot.kubevirt.io/v1beta1"] != 1 {
				t.Fatalf("discovery requests: %+v", calls)
			}
		})
	}
}

func TestDiscoveryGapIsReportedWithoutBlockingCleanup(t *testing.T) {
	e := &ExecutionInventory{
		ctx: t.Context(), tracker: &failingTracker{}, ledger: core.NewMemoryLedger[K8sKey](),
		discoveryGaps: []string{"discover snapshot.kubevirt.io/v1beta1: forbidden"}, changed: make(chan struct{}),
	}
	e.tracking = inventory.NewTracking[K8sKey](e.tracker, e.ledger)
	result, err := e.WaitClean(t.Context())
	if err != nil || len(result.Gaps) != 1 || !strings.Contains(result.Gaps[0], "forbidden") {
		t.Fatalf("discovery failure not reported: %+v, %v", result, err)
	}
}
