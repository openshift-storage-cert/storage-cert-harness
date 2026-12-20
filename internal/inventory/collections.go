package inventory

import (
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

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
		schema.FromAPIVersionAndKind("snapshot.storage.k8s.io/v1", "VolumeSnapshotContent"),
	} {
		mapper.Add(kind, meta.RESTScopeRoot)
	}
	return mapper
}
