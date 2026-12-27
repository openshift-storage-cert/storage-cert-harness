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
	"time"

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

func TestVolumeAttachmentClientUsesDiscoveryServiceAccount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != attachmentPath || req.Header.Get("Authorization") != "Bearer fixture-service-account" {
			t.Error("VolumeAttachment request did not use the discovery service account")
			writeStatus(w, http.StatusForbidden, metav1.StatusReasonForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeAttachmentList(w, "", testAttachment("disk-a", "pv-a", "storage.example", "node-a"))
	}))
	defer server.Close()
	service := &Service{tunnel: &tunnel{
		config: &rest.Config{Host: server.URL, BearerToken: "fixture-harness-user"},
		base:   "http://127.0.0.1", token: "fixture-service-account", expires: time.Now().Add(time.Hour),
	}}
	resource, err := service.volumeAttachments(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	items, err := resource.List(t.Context(), metav1.ListOptions{})
	if err != nil || len(items.Items) != 1 {
		t.Fatalf("restricted VolumeAttachment LIST failed: %+v, %v", items, err)
	}
}
