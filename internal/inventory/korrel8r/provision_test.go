package korrel8r

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
)

func TestProvisionRollsBackOnlyCreatedResources(t *testing.T) {
	for _, tc := range []struct {
		reject string
		want   []string
	}{
		{"clusterroles", []string{"namespaces"}},
		{"clusterrolebindings", []string{"clusterroles", "namespaces"}},
		{"deployments", []string{"clusterrolebindings", "clusterroles", "namespaces"}},
	} {
		t.Run(tc.reject, func(t *testing.T) {
			var deleted []string
			const ns = "harness-korrel8r-test"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodDelete {
					resource := path.Base(path.Dir(r.URL.Path))
					var opts metav1.DeleteOptions
					if json.NewDecoder(r.Body).Decode(&opts) != nil || opts.Preconditions == nil || opts.Preconditions.UID == nil || string(*opts.Preconditions.UID) != resource+"-uid" || path.Base(r.URL.Path) != ns {
						t.Errorf("unprotected delete %s", r.URL.Path)
					}
					deleted = append(deleted, resource)
					_ = json.NewEncoder(w).Encode(metav1.Status{Status: metav1.StatusSuccess})
					return
				}
				if r.Method != http.MethodPost {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					w.WriteHeader(500)
					return
				}
				resource := path.Base(r.URL.Path)
				if resource == tc.reject {
					w.WriteHeader(http.StatusForbidden)
					_, _ = fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403,"message":"fixture refused setup"}`)
					return
				}
				var obj unstructured.Unstructured
				if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
					t.Error(err)
					return
				}
				if resource == "namespaces" {
					obj.SetName(ns)
				}
				if strings.HasPrefix(resource, "clusterrole") && obj.GetName() != ns {
					t.Errorf("unscoped RBAC name %s", obj.GetName())
				}
				obj.SetUID(types.UID(resource + "-uid"))
				_ = json.NewEncoder(w).Encode(&obj)
			}))
			service, err := Provision(t.Context(), &rest.Config{Host: server.URL, QPS: -1})
			server.Close()
			if err == nil || service != nil || !strings.Contains(err.Error(), "fixture refused setup") || !slices.Equal(deleted, tc.want) {
				t.Fatalf("err=%v deleted=%v", err, deleted)
			}
		})
	}
}

func TestInvalidGraphIsNotSuccessfulDiscovery(t *testing.T) {
	for _, body := range []string{
		`{"truncation":{"condition":"totalLimit"}}`,
		`{"nodes":[{"class":"k8s:PersistentVolume.v1","result":[{}]}],"edges":[{"start":"k8s:PersistentVolumeClaim.v1","goal":"k8s:PersistentVolume.v1","rules":[{"name":"unrelated"}]}]}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, body) }))
		src := object{Kind: "PersistentVolumeClaim", APIVersion: "v1"}
		result, err := NewClient(server.URL).related(t.Context(), src, "PVCToPV", "k8s:PersistentVolume.v1")
		server.Close()
		if err == nil || len(result) != 0 {
			t.Errorf("accepted unverified graph %s", body)
		}
	}
}
