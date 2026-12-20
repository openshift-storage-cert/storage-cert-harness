//go:build teardown_e2e

package teardown_test

import (
	"crypto/subtle"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	inventory "github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientapi "k8s.io/client-go/tools/clientcmd/api"
)

// Drop a live ConfigMap watch at the marker, expire its reconnect, and signal successful relist and resume.
func scopedWatchProxy(t *testing.T, ns string) (string, <-chan struct{}) {
	t.Helper()
	config := must(kube.Config(kc))
	target := must(url.Parse(config.Host))
	transport := must(rest.TransportFor(config))
	token := uuid.NewString()
	exactNamespace := "/api/v1/namespaces/" + ns
	allowed := map[string]bool{exactNamespace: true}
	for _, collection := range inventory.WorkloadCollections() {
		prefix := "/apis/"
		if collection.Kind.Group == "" {
			prefix = "/api/"
		}
		allowed[prefix+collection.Kind.GroupVersion().String()+"/namespaces/"+ns+"/"+collection.Resource] = true
	}
	const (
		streaming int32 = iota
		interrupted
		expired
		relisted
		resumed
	)
	var phase atomic.Int32
	recovered := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !allowed[r.URL.Path] || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		maps := r.URL.Path == exactNamespace+"/configmaps"
		watching := r.URL.Query().Get("watch") == "true"
		w.Header().Set("Content-Type", "application/json")
		if maps && watching && phase.CompareAndSwap(interrupted, expired) {
			w.WriteHeader(http.StatusGone)
			io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Expired","code":410}`)
			return
		}
		u := *target
		u.Path, u.RawQuery = r.URL.Path, r.URL.RawQuery
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u.String(), nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req.Header.Set("Accept", "application/json")
		resp, err := transport.RoundTrip(req)
		if err != nil {
			if r.Context().Err() == nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
			}
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		if resp.StatusCode != http.StatusOK || !watching {
			_, err := io.Copy(w, resp.Body)
			if err == nil && maps && !watching && resp.StatusCode == http.StatusOK {
				phase.CompareAndSwap(expired, relisted)
			}
			return
		}
		w.(http.Flusher).Flush()
		if maps && phase.CompareAndSwap(relisted, resumed) {
			close(recovered)
		}
		dec, enc := json.NewDecoder(resp.Body), json.NewEncoder(w)
		for {
			var event json.RawMessage
			if dec.Decode(&event) != nil || enc.Encode(event) != nil {
				return
			}
			w.(http.Flusher).Flush()
			if maps && phase.Load() == streaming {
				var e struct {
					Type   string
					Object struct{ Metadata struct{ Name string } }
				}
				if json.Unmarshal(event, &e) == nil && e.Type == "ADDED" && e.Object.Metadata.Name == "expire-watch" && phase.CompareAndSwap(streaming, interrupted) {
					return
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "tracker.kubeconfig")
	cfg := clientapi.NewConfig()
	cfg.Clusters["proxy"] = &clientapi.Cluster{Server: server.URL, CertificateAuthorityData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	cfg.AuthInfos["fixture"] = &clientapi.AuthInfo{Token: token}
	cfg.Contexts["proxy"] = &clientapi.Context{Cluster: "proxy", AuthInfo: "fixture"}
	cfg.CurrentContext = "proxy"
	check(clientcmd.WriteToFile(*cfg, path))
	return path, recovered
}

func TestScopedWatchExpiry(t *testing.T) {
	d := newDirect(t)
	name := testNamespace()
	path, recovered := scopedWatchProxy(t, name)
	p := startPlan(t, "watch-expiry", path, name)
	first := p.next(t, "EX-001")
	ns := d.ns(t, name, first.id)
	marker := identity(d.create(t.Context(), "ConfigMap", name, "expire-watch", "", nil))
	select {
	case <-recovered:
	case <-time.After(90 * time.Second):
		t.Fatal("ConfigMap watch did not relist and reopen after the injected 410")
	}
	close(first.release)
	p.report(t, first, "before-teardown", "tracking", []ref{ns, marker})
	check(d.remove(t.Context(), ns))
	second := p.next(t, "EX-002")
	report := p.report(t, first, "finish", "unverified", []ref{ns, marker})
	if !strings.Contains(report, "Kind=ConfigMap: watch resource version expired") || !d.gone(t.Context(), ns) || !d.gone(t.Context(), marker) {
		t.Fatalf("expected deleted objects and the injected coverage gap:\n%s", report)
	}
	replacement := d.ns(t, name, second.id)
	if ns.UID == replacement.UID || first.id == second.id {
		t.Fatal("namespace or execution identity was reused")
	}
	newMarker := identity(d.create(t.Context(), "ConfigMap", name, "expire-watch", "", nil))
	refs := []ref{replacement, newMarker}
	close(second.release)
	p.report(t, second, "before-teardown", "tracking", refs)
	check(d.remove(t.Context(), replacement))
	p.finish(t)
	p.report(t, second, "finish", "deleted", refs)
	for _, r := range refs {
		if !d.gone(t.Context(), r) {
			t.Fatal("recorded deleted while still live", r)
		}
	}
}
