package example

import (
	"context"
	"fmt"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	inventory "github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

func liveCluster(tr core.TestRequirement) (string, bool) {
	enabled, _ := tr.Params["cleanup_fixture"].(bool)
	config, _ := tr.Params["kubeconfig"].(string)
	return config, enabled
}

type cleanupFixture struct {
	namespaces dynamic.ResourceInterface
	name, id   string
}

func provisionCleanup(ctx context.Context, rc *core.RunCtx, bag *core.Bag, kubeconfig string) error {
	if rc.ExecutionID == "" {
		return fmt.Errorf("example cleanup fixture requires an execution ID")
	}
	cfg, err := kube.Config(kubeconfig)
	if err != nil {
		return err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	ns := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"})
	f := cleanupFixture{ns, "example-" + rc.ExecutionID, rc.ExecutionID}
	bag.Set("cleanup_fixture", f)
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("v1")
	obj.SetKind("Namespace")
	obj.SetName(f.name)
	obj.SetLabels(map[string]string{inventory.ExecutionLabel: f.id})
	if _, err = ns.Create(ctx, obj, metav1.CreateOptions{}); err != nil {
		return err
	}
	bag.Set("namespace", f.name)
	claim := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"storageClassName": "", "accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "1Mi"}}}}}
	claim.SetAPIVersion("v1")
	claim.SetKind("PersistentVolumeClaim")
	claim.SetName("example-data")
	claim.SetNamespace(f.name)
	_, err = client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}).Namespace(f.name).Create(ctx, claim, metav1.CreateOptions{})
	return err
}

func (f cleanupFixture) remove(ctx context.Context) error {
	obj, err := f.namespaces.Get(ctx, f.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if obj.GetLabels()[inventory.ExecutionLabel] != f.id {
		return fmt.Errorf("example namespace %s belongs to a different execution", f.name)
	}
	uid := obj.GetUID()
	err = f.namespaces.Delete(ctx, f.name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
