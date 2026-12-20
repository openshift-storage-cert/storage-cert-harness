package k8s_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	inventory "github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/korrel8r"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// Run the released REST server against the same ephemeral Kubernetes fixture as the tracker.
func realServer(t *testing.T, api *inventory.TrackerTestAPI, binary string) *korrel8r.Discovery {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	cmd := exec.CommandContext(t.Context(), binary, "web", "--config=korrel8r/rules.yaml", "--http="+addr, "--unsafe-shared-session", "--mcp=false")
	cmd.Env = append(os.Environ(), "KUBECONFIG="+api.Kubeconfig())
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	for range 200 {
		if c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond); err == nil {
			_ = c.Close()
			return korrel8r.NewClient("http://" + addr)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("Korrel8r failed to start")
	return nil
}

type fixtureService struct {
	*korrel8r.Discovery
	closed bool
}

func (s *fixtureService) Close(context.Context) error { s.closed = true; return nil }

func fixtureServer(t *testing.T, api *inventory.TrackerTestAPI) *korrel8r.Discovery {
	t.Helper()
	if bin := os.Getenv("KORREL8R_TEST_BINARY"); bin != "" {
		return realServer(t, api, bin)
	}
	cfg, err := kube.Config(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	cfg.QPS = -1
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1alpha1/objects", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.SplitN(r.URL.Query().Get("query"), ":", 3)
		var selector struct{ Namespace, Name string }
		if len(parts) != 3 || json.Unmarshal([]byte(parts[2]), &selector) != nil || selector.Name == "" {
			http.Error(w, "invalid selector", 400)
			return
		}
		obj, err := fixtureGet(r.Context(), client, parts[1], selector.Namespace, selector.Name)
		if err != nil && !apierrors.IsNotFound(err) {
			http.Error(w, "fixture named lookup failed", http.StatusForbidden)
			return
		}
		if obj == nil {
			_, _ = io.WriteString(w, "[]")
			return
		}
		_ = json.NewEncoder(w).Encode([]any{obj})
	})
	mux.HandleFunc("POST /api/v1alpha1/graphs/goals", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Goals []string
			Start struct {
				Class   string
				Objects []unstructured.Unstructured
			}
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Goals) != 1 || len(req.Start.Objects) != 1 {
			http.Error(w, "invalid graph request", 400)
			return
		}
		goal, src := req.Goals[0], req.Start.Objects[0]
		rule, ns, names := fixtureTargets(src)
		results := []any{}
		for _, name := range names {
			if obj, _ := fixtureGet(r.Context(), client, strings.TrimPrefix(goal, "k8s:"), ns, name); obj != nil {
				results = append(results, obj)
			}
		}
		if len(results) == 0 {
			_, _ = io.WriteString(w, "{}")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"edges": []any{map[string]any{"start": req.Start.Class, "goal": goal, "rules": []any{map[string]string{"name": rule}}}},
			"nodes": []any{map[string]any{"class": goal, "result": results}},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return korrel8r.NewClient(srv.URL)
}

func fixtureGet(ctx context.Context, client dynamic.Interface, class, ns, name string) (*unstructured.Unstructured, error) {
	parts := strings.SplitN(class, ".", 3)
	gvk := schema.GroupVersionKind{Version: "v1", Kind: parts[0]}
	if len(parts) == 3 {
		gvk.Version, gvk.Group = parts[1], parts[2]
	}
	gvr, _ := meta.UnsafeGuessKindToResource(gvk)
	return client.Resource(gvr).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
}

func fixtureTargets(src unstructured.Unstructured) (string, string, []string) {
	get := func(path ...string) string { v, _, _ := unstructured.NestedString(src.Object, path...); return v }
	switch src.GetKind() {
	case "PersistentVolumeClaim":
		return "PVCToPV", "", []string{get("spec", "volumeName")}
	case "StorageClass":
		return "ExperimentClassToProfile", "", []string{src.GetName()}
	case "VolumeSnapshot":
		return "ExperimentSnapshotToContent", "", []string{get("status", "boundVolumeSnapshotContentName")}
	case "Pod":
		var names []string
		vols, _, _ := unstructured.NestedSlice(src.Object, "spec", "volumes")
		for _, vol := range vols {
			if name, ok, _ := unstructured.NestedString(vol.(map[string]any), "persistentVolumeClaim", "claimName"); ok {
				names = append(names, name)
			}
		}
		return "PodToPVC", src.GetNamespace(), names
	case "PersistentVolume":
		if name := get("attachmentName"); name != "" {
			return "PVToVolumeAttachment", "", []string{name}
		}
	}
	return "", "", nil
}
