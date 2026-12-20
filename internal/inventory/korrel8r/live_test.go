package korrel8r

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	inventory "github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestLivePVCDiscovery(t *testing.T) {
	path, ns, name, uid := os.Getenv("KORREL8R_TEST_KUBECONFIG"), os.Getenv("KORREL8R_TEST_NAMESPACE"), os.Getenv("KORREL8R_TEST_PVC"), os.Getenv("KORREL8R_TEST_UID")
	if path == "" || ns == "" || name == "" || uid == "" {
		t.Skip("set KORREL8R_TEST_KUBECONFIG, KORREL8R_TEST_NAMESPACE, KORREL8R_TEST_PVC, KORREL8R_TEST_UID")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cfg, err := kube.Config(path)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Provision(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(t.Context()); err != nil {
			t.Error(err)
		}
	})
	result, err := d.FindRelated(ctx, core.Resource{Source: "kubernetes", APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: ns, Name: name, UID: uid}, liveSources(t, ctx, cfg, ns, name, "persistentvolumeclaims"))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Resources) != 1 || len(result.Relationships) != 1 || !result.Relationships[0].Attribution {
		t.Fatalf("unexpected discovery: %+v", result)
	}
	t.Logf("PVC %s/%s (%s) -> PV %s (%s)", ns, name, uid, result.Resources[0].Name, result.Resources[0].UID)
}

func TestLivePodDiscovery(t *testing.T) {
	path, ns, name, uid := os.Getenv("KORREL8R_TEST_KUBECONFIG"), os.Getenv("KORREL8R_TEST_NAMESPACE"), os.Getenv("KORREL8R_TEST_POD"), os.Getenv("KORREL8R_TEST_POD_UID")
	if path == "" || ns == "" || name == "" || uid == "" {
		t.Skip("set KORREL8R_TEST_KUBECONFIG, KORREL8R_TEST_NAMESPACE, KORREL8R_TEST_POD, KORREL8R_TEST_POD_UID")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cfg, err := kube.Config(path)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Provision(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(t.Context()); err != nil {
			t.Error(err)
		}
	})
	result, err := d.FindRelated(ctx, core.Resource{Source: "kubernetes", APIVersion: "v1", Kind: "Pod", Namespace: ns, Name: name, UID: uid}, liveSources(t, ctx, cfg, ns, name, "pods"))
	if err != nil {
		t.Fatal(err)
	}
	var pv, attachment, consumption bool
	for _, r := range result.Resources {
		t.Logf("related %s %s (%s)", r.Kind, r.Name, r.UID)
		pv = pv || r.Kind == "PersistentVolume"
		attachment = attachment || r.Kind == "VolumeAttachment"
	}
	for _, r := range result.Relationships {
		consumption = consumption || r.Consumption
	}
	if !pv || !attachment || !consumption {
		t.Fatalf("incomplete pod discovery: %+v", result)
	}
}

func liveSources(t *testing.T, ctx context.Context, cfg *rest.Config, ns, name, resource string) *inventory.Ledger {
	t.Helper()
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ledger := inventory.New("live")
	read := func(resource, name string) inventory.Object {
		src, err := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: resource}).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		obj, err := inventory.FromObject(src.GroupVersionKind(), src)
		if err != nil {
			t.Fatal(err)
		}
		if err := ledger.Observe(core.EventUpsert, obj.Evidence(), time.Now()); err != nil {
			t.Fatal(err)
		}
		return obj
	}
	src := read(resource, name)
	for _, link := range src.Relationships {
		if link.Consumption {
			read("persistentvolumeclaims", link.Target.Name)
		}
	}
	return ledger
}
