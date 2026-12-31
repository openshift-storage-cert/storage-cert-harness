package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

type WorkloadDiscovery struct {
	Kinds []schema.GroupVersionKind
	Gaps  []string
}

func DiscoverWorkloadKinds(ctx context.Context, cfg *rest.Config, logger *slog.Logger) (WorkloadDiscovery, error) {
	config := dynamic.ConfigFor(cfg)
	config.GroupVersion = nil
	config.APIPath = "/"
	client, err := rest.UnversionedRESTClientFor(config)
	if err != nil {
		return WorkloadDiscovery{}, err
	}
	type groupResult struct {
		resources *metav1.APIResourceList
		err       error
	}
	groups := make(map[schema.GroupVersion]groupResult)
	var result WorkloadDiscovery
	for _, kind := range workloadKinds() {
		if err := ctx.Err(); err != nil {
			return WorkloadDiscovery{}, err
		}
		gv := kind.GroupVersion()
		group, ok := groups[gv]
		if !ok {
			path := []string{"apis", gv.Group, gv.Version}
			if gv.Group == "" {
				path = []string{"api", gv.Version}
			}
			request, cancel := context.WithTimeout(ctx, 15*time.Second)
			response := client.Get().AbsPath(path...).Do(request)
			cancel()
			group.err = response.Error()
			if group.err == nil {
				data, _ := response.Raw()
				group.resources = &metav1.APIResourceList{}
				group.err = json.Unmarshal(data, group.resources)
				if group.err == nil && group.resources.GroupVersion != gv.String() {
					group.err = fmt.Errorf("unexpected discovery group version %q", group.resources.GroupVersion)
				}
				if group.err == nil && group.resources.APIResources == nil {
					group.err = fmt.Errorf("missing discovery resource list")
				}
			}
			groups[gv] = group
			if group.err != nil && !apierrors.IsNotFound(group.err) {
				result.Gaps = append(result.Gaps, fmt.Sprintf("discover %s: %v", gv, group.err))
			}
		}
		if group.err != nil && !apierrors.IsNotFound(group.err) {
			result.Kinds = append(result.Kinds, kind)
			continue
		}
		found := false
		if group.resources != nil {
			for _, resource := range group.resources.APIResources {
				if resource.Kind == kind.Kind && !strings.Contains(resource.Name, "/") {
					if !resource.Namespaced {
						result.Gaps = append(result.Gaps, fmt.Sprintf("discover %s: expected namespaced resource", kind))
						break
					}
					found = true
					break
				}
			}
		}
		if found {
			result.Kinds = append(result.Kinds, kind)
		} else if logger != nil {
			logger.Info("inventory: API unavailable; skipping watch", "kind", kind.String())
		}
	}
	return result, nil
}

func workloadKinds() []schema.GroupVersionKind {
	var kinds []schema.GroupVersionKind
	add := func(version string, names ...string) {
		for _, name := range names {
			kinds = append(kinds, schema.FromAPIVersionAndKind(version, name))
		}
	}
	add("v1", "Pod", "PersistentVolumeClaim", "ConfigMap", "Secret", "ServiceAccount")
	add("kubevirt.io/v1", "VirtualMachine", "VirtualMachineInstance", "VirtualMachineInstanceMigration")
	add("cdi.kubevirt.io/v1beta1", "DataVolume", "DataSource", "VolumeImportSource")
	add("snapshot.kubevirt.io/v1beta1", "VirtualMachineSnapshot", "VirtualMachineSnapshotContent")
	add("snapshot.storage.k8s.io/v1", "VolumeSnapshot")
	add("apps/v1", "ControllerRevision")
	add("policy/v1", "PodDisruptionBudget")
	add("rbac.authorization.k8s.io/v1", "RoleBinding")
	return kinds
}

func RESTMapper() meta.RESTMapper {
	mapper := meta.NewDefaultRESTMapper(nil)
	for _, kind := range workloadKinds() {
		mapper.Add(kind, meta.RESTScopeNamespace)
	}
	for _, kind := range []schema.GroupVersionKind{
		namespaceKind, schema.FromAPIVersionAndKind("v1", "PersistentVolume"),
		schema.FromAPIVersionAndKind("cdi.kubevirt.io/v1beta1", "StorageProfile"),
		schema.FromAPIVersionAndKind("storage.k8s.io/v1", "StorageClass"),
		schema.FromAPIVersionAndKind("storage.k8s.io/v1", "VolumeAttachment"),
		schema.FromAPIVersionAndKind("storage.k8s.io/v1", "CSIDriver"),
		schema.FromAPIVersionAndKind("snapshot.storage.k8s.io/v1", "VolumeSnapshotContent"),
	} {
		mapper.Add(kind, meta.RESTScopeRoot)
	}
	return mapper
}
