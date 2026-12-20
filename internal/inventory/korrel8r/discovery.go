package korrel8r

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	inventory "github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type object struct {
	AttachmentName string `json:"attachmentName,omitempty"`
	APIVersion     string `json:"apiVersion"`
	Kind           string `json:"kind"`
	Metadata       struct {
		Name            string `json:"name"`
		Namespace       string `json:"namespace"`
		UID             string `json:"uid"`
		OwnerReferences []struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Name       string `json:"name"`
			UID        string `json:"uid"`
		} `json:"ownerReferences"`
	} `json:"metadata"`
	Status struct {
		BoundVolumeSnapshotContentName string `json:"boundVolumeSnapshotContentName"`
	} `json:"status"`
	Spec struct {
		AttachRequired *bool  `json:"attachRequired"`
		NodeName       string `json:"nodeName"`
		Attacher       string `json:"attacher"`
		Source         struct {
			PersistentVolumeName *string `json:"persistentVolumeName"`
		} `json:"source"`
		CSI *struct {
			Driver       string `json:"driver"`
			VolumeHandle string `json:"volumeHandle"`
		} `json:"csi"`
		Volumes []struct {
			PersistentVolumeClaim *struct {
				ClaimName string `json:"claimName"`
			} `json:"persistentVolumeClaim"`
		} `json:"volumes"`
		VolumeSnapshotRef *corev1.ObjectReference `json:"volumeSnapshotRef"`
		VolumeName        string                  `json:"volumeName"`
		ClaimRef          *corev1.ObjectReference `json:"claimRef"`
	} `json:"spec"`
}

// Supports reports the resource kinds currently handled by this adapter.
func (d Discovery) Supports(resource core.Resource) bool {
	return resource.Source == "kubernetes" && ((resource.Kind == "PersistentVolumeClaim" && resource.APIVersion == "v1") || (resource.Kind == "VolumeSnapshot" && resource.APIVersion == "snapshot.storage.k8s.io/v1") || (resource.Kind == "StorageClass" && resource.APIVersion == "storage.k8s.io/v1") || (resource.Kind == "Pod" && resource.APIVersion == "v1"))
}

// FindRelated submits the recorded source even when it has already disappeared.
func (d Discovery) FindRelated(ctx context.Context, start core.Resource, reader inventory.ResourceReader) (inventory.DiscoveryResult, error) {
	var result inventory.DiscoveryResult
	if reader == nil || !d.Supports(start) || start.Name == "" || start.UID == "" || (start.Kind == "StorageClass") != (start.Namespace == "") {
		return result, fmt.Errorf("invalid discovery source %s/%s", start.Kind, start.Name)
	}
	record, ok := reader.GetByID(start.Source, start.UID)
	if !ok || record.PresentBeforeExecution || record.Kind != start.Kind || record.APIVersion != start.APIVersion || record.Name != start.Name || record.Namespace != start.Namespace {
		return result, fmt.Errorf("unverified discovery source %s/%s", start.Kind, start.Name)
	}
	src, err := recordedObject(record)
	if err != nil {
		return result, err
	}
	switch start.Kind {
	case "Pod":
		return d.pod(ctx, start, src, reader)
	case "StorageClass":
		return d.storageProfile(ctx, start, src, record.DeleteObserved)
	default:
		target, err := d.boundTarget(ctx, src, record.DeleteObserved)
		if err != nil || target.Metadata.UID == "" {
			return result, err
		}
		addBoundResource(&result, start, target)
		return result, nil
	}
}

// recordedObject converts the translator's allowlisted fields to the REST wire format.
func recordedObject(r inventory.Record) (object, error) {
	var src object
	if r.Kind != "StorageClass" {
		payload := r.SourceData()
		if payload == nil {
			return src, fmt.Errorf("missing source fields for %s %s", r.Kind, r.Name)
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return src, err
		}
		if err := json.Unmarshal(raw, &src); err != nil {
			return src, err
		}
	}
	src.APIVersion, src.Kind = r.APIVersion, r.Kind
	src.Metadata.Name, src.Metadata.Namespace, src.Metadata.UID = r.Name, r.Namespace, r.UID
	return src, nil
}

// Double-check an empty graph before treating a deleted source's target as gone.
func (d Discovery) relatedTarget(ctx context.Context, src object, rule, goal, name string, deleted bool) ([]object, error) {
	targets, err := d.related(ctx, src, rule, goal)
	if err != nil || len(targets) > 0 || !deleted {
		return targets, err
	}
	items, err := d.objects(ctx, goal+":"+fmt.Sprintf(`{"name":%q}`, name))
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return nil, fmt.Errorf("missing %s relationship for existing %s %s", rule, goal, name)
}

func (d Discovery) boundTarget(ctx context.Context, src object, deleted bool) (object, error) {
	rule, kind, version, name := "PVCToPV", "PersistentVolume", "v1", src.Spec.VolumeName
	if src.Kind == "VolumeSnapshot" {
		rule, kind, version, name = "ExperimentSnapshotToContent", "VolumeSnapshotContent", src.APIVersion, src.Status.BoundVolumeSnapshotContentName
	}
	if name == "" {
		return object{}, nil
	}
	goal := class(kind, version)
	targets, err := d.relatedTarget(ctx, src, rule, goal, name, deleted)
	if err != nil || (deleted && len(targets) == 0) {
		return object{}, err
	}
	if len(targets) != 1 {
		return object{}, fmt.Errorf("bound %s %s not uniquely resolved", kind, name)
	}
	target := targets[0]
	ref := target.Spec.ClaimRef
	if src.Kind == "VolumeSnapshot" {
		ref = target.Spec.VolumeSnapshotRef
	}
	if target.Kind != kind || target.APIVersion != version || target.Metadata.Name != name || target.Metadata.Namespace != "" || target.Metadata.UID == "" || !referencesSource(ref, src, deleted) {
		return object{}, fmt.Errorf("%s %s identity or binding could not be confirmed", kind, name)
	}
	if ref.UID == "" {
		if err := d.confirmBinding(ctx, src, name); err != nil {
			return object{}, err
		}
	}
	return target, nil
}

// A name-only reverse reference needs a live source with the expected UID and binding.
func (d Discovery) confirmBinding(ctx context.Context, src object, name string) error {
	selector, _ := json.Marshal(map[string]string{"name": src.Metadata.Name, "namespace": src.Metadata.Namespace})
	items, err := d.objects(ctx, class(src.Kind, src.APIVersion)+":"+string(selector))
	if err != nil {
		return err
	}
	if len(items) != 1 || items[0].Metadata.UID != src.Metadata.UID || items[0].Metadata.Namespace != src.Metadata.Namespace || items[0].Metadata.Name != src.Metadata.Name || items[0].Kind != src.Kind || items[0].APIVersion != src.APIVersion {
		return fmt.Errorf("unverified source for name-only binding to %s", name)
	}
	bound := items[0].Spec.VolumeName
	if src.Kind == "VolumeSnapshot" {
		bound = items[0].Status.BoundVolumeSnapshotContentName
	}
	if bound != name {
		return fmt.Errorf("source no longer bound to %s", name)
	}
	return nil
}

func referencesSource(ref *corev1.ObjectReference, src object, requireUID bool) bool {
	return ref != nil && ref.Name == src.Metadata.Name && ref.Namespace == src.Metadata.Namespace &&
		(string(ref.UID) == src.Metadata.UID || (!requireUID && ref.UID == ""))
}

func addBoundResource(result *inventory.DiscoveryResult, claim core.Resource, pv object) core.Resource {
	resource := core.Resource{Source: "kubernetes", APIVersion: pv.APIVersion, Kind: pv.Kind, Name: pv.Metadata.Name, UID: pv.Metadata.UID}
	var data runtime.Object
	if pv.Kind == "PersistentVolume" {
		disk := &corev1.PersistentVolume{}
		disk.Spec.ClaimRef = pv.Spec.ClaimRef
		if csi := pv.Spec.CSI; csi != nil {
			disk.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: csi.Driver, VolumeHandle: csi.VolumeHandle}
		}
		data = disk
	}
	result.AddResource(resource, data)
	result.Relationships = append(result.Relationships, inventory.DiscoveredRelationship{From: resource, To: claim, Kind: "bound-to", Attribution: true})
	return resource
}

func (d Discovery) storageProfile(ctx context.Context, start core.Resource, src object, deleted bool) (inventory.DiscoveryResult, error) {
	profiles, err := d.relatedTarget(ctx, src, "ExperimentClassToProfile", "k8s:StorageProfile.v1beta1.cdi.kubevirt.io", start.Name, deleted)
	if err != nil {
		return inventory.DiscoveryResult{}, err
	}
	if deleted && len(profiles) == 0 {
		return inventory.DiscoveryResult{}, nil
	}
	if len(profiles) != 1 {
		return inventory.DiscoveryResult{}, fmt.Errorf("storage profile not uniquely resolved")
	}
	profile := profiles[0]
	if profile.Kind != "StorageProfile" || profile.APIVersion != "cdi.kubevirt.io/v1beta1" || profile.Metadata.Name != start.Name || profile.Metadata.Namespace != "" || profile.Metadata.UID == "" {
		return inventory.DiscoveryResult{}, fmt.Errorf("storage profile identity could not be confirmed")
	}
	owned := false
	for _, owner := range profile.Metadata.OwnerReferences {
		if owner.UID == start.UID && owner.Name == start.Name && owner.Kind == "StorageClass" && owner.APIVersion == start.APIVersion {
			owned = true
		}
	}
	if !owned {
		return inventory.DiscoveryResult{}, fmt.Errorf("storage profile ownership could not be confirmed")
	}
	resource := core.Resource{Source: "kubernetes", APIVersion: profile.APIVersion, Kind: profile.Kind, Name: profile.Metadata.Name, UID: profile.Metadata.UID}
	return inventory.DiscoveryResult{Resources: []core.Resource{resource}, Relationships: []inventory.DiscoveredRelationship{{From: resource, To: start, Kind: "owned-by", Attribution: true}}}, nil
}

func (d Discovery) pod(ctx context.Context, start core.Resource, pod object, reader inventory.ResourceReader) (inventory.DiscoveryResult, error) {
	var result inventory.DiscoveryResult
	names := map[string]bool{}
	for _, v := range pod.Spec.Volumes {
		if pvc := v.PersistentVolumeClaim; pvc != nil && pvc.ClaimName != "" {
			names[pvc.ClaimName] = true
		}
	}
	if len(names) == 0 {
		return result, nil
	}
	items, err := d.related(ctx, pod, "PodToPVC", "k8s:PersistentVolumeClaim.v1")
	var failures []error
	if err != nil {
		failures = append(failures, err)
	}
	claims := map[string]object{}
	for _, item := range items {
		if item.APIVersion != "v1" || item.Kind != "PersistentVolumeClaim" || item.Metadata.Namespace != start.Namespace || item.Metadata.UID == "" || !names[item.Metadata.Name] {
			failures = append(failures, fmt.Errorf("invalid Pod claim for %s", start.Name))
			continue
		}
		claims[item.Metadata.Name] = item
	}
	volumes := make(map[string]podVolume)
	for name := range names {
		if err := d.followClaim(ctx, reader, start, name, claims[name], &result, volumes); err != nil {
			failures = append(failures, fmt.Errorf("pod %s claim %s: %w", start.Name, name, err))
		}
	}
	result, err = d.resultWithAttachments(ctx, result, pod.Spec.NodeName, volumes)
	return result, errors.Join(append(failures, err)...)
}

func (d Discovery) followClaim(ctx context.Context, reader inventory.ResourceReader, pod core.Resource, name string, live object, result *inventory.DiscoveryResult, volumes map[string]podVolume) error {
	kind := inventory.ResourceKind{Source: pod.Source, APIVersion: "v1", Kind: "PersistentVolumeClaim"}
	records := reader.FindByName(kind, pod.Namespace, name)
	if len(records) != 1 {
		return fmt.Errorf("claim not uniquely recorded")
	}
	record := records[0]
	if record.PresentBeforeExecution {
		return nil
	}
	if live.Metadata.UID != "" && live.Metadata.UID != record.UID {
		return fmt.Errorf("claim identity changed")
	}
	if live.Metadata.UID == "" && !record.DeleteObserved {
		return fmt.Errorf("missing claim correlation")
	}
	claim, err := recordedObject(record)
	if err != nil {
		return err
	}
	ref := record.Observation.Resource()
	result.Relationships = append(result.Relationships, inventory.DiscoveredRelationship{From: pod, To: ref, Kind: "uses", Consumption: true})
	if claim.Spec.VolumeName == "" {
		return nil
	}
	pvKind := inventory.ResourceKind{Source: pod.Source, APIVersion: "v1", Kind: "PersistentVolume"}
	recorded := reader.FindByName(pvKind, "", claim.Spec.VolumeName)
	if len(recorded) == 1 && recorded[0].DeleteObserved {
		old := recorded[0]
		pv, err := recordedObject(old)
		if err != nil {
			return err
		}
		if old.PresentBeforeExecution || !referencesSource(pv.Spec.ClaimRef, claim, true) {
			return fmt.Errorf("unverified recorded PV %s", old.Name)
		}
		volumes[old.Name] = podVolume{resource: old.Observation.Resource(), pv: pv}
		return nil
	}
	pv, err := d.boundTarget(ctx, claim, record.DeleteObserved)
	if err != nil {
		return err
	}
	if pv.Metadata.UID != "" {
		addPodVolume(result, volumes, ref, pv)
	}
	return nil
}

type podVolume struct {
	resource core.Resource
	pv       object
}

func addPodVolume(result *inventory.DiscoveryResult, volumes map[string]podVolume, claim core.Resource, pv object) {
	ref := addBoundResource(result, claim, pv)
	volumes[ref.Name] = podVolume{resource: ref, pv: pv}
}

func (d Discovery) resultWithAttachments(ctx context.Context, result inventory.DiscoveryResult, node string, volumes map[string]podVolume) (inventory.DiscoveryResult, error) {
	var failures []error
	optional := make(map[string]bool)
	for _, volume := range volumes {
		if err := d.addAttachment(ctx, &result, node, volume, optional); err != nil {
			failures = append(failures, err)
		}
	}
	return result, errors.Join(failures...)
}

func (d Discovery) addAttachment(ctx context.Context, result *inventory.DiscoveryResult, node string, volume podVolume, optional map[string]bool) error {
	csi := volume.pv.Spec.CSI
	if node == "" || csi == nil || csi.Driver == "" {
		return nil
	}
	if csi.VolumeHandle == "" {
		return fmt.Errorf("volume attachment for PV %s on %s has no CSI volume handle", volume.resource.Name, node)
	}
	// Empty graphs omit the query, so share the candidate name with the tracker for late arrivals.
	name := fmt.Sprintf("csi-%x", sha256.Sum256([]byte(csi.VolumeHandle+csi.Driver+node)))
	volume.pv.AttachmentName = name
	items, lookupErr := d.related(ctx, volume.pv, "PVToVolumeAttachment", "k8s:VolumeAttachment.v1.storage.k8s.io")
	binding := inventory.AttachmentBinding{Volume: volume.resource, Driver: csi.Driver, Node: node}
	var err error
	if len(items) > 0 {
		attachment := items[0]
		pvName := attachment.Spec.Source.PersistentVolumeName
		if len(items) != 1 || attachment.Kind != "VolumeAttachment" || attachment.APIVersion != "storage.k8s.io/v1" || attachment.Metadata.Namespace != "" || attachment.Metadata.Name != name || attachment.Metadata.UID == "" || pvName == nil || !binding.Matches(*pvName, attachment.Spec.Attacher, attachment.Spec.NodeName) {
			return fmt.Errorf("volume attachment %s could not be verified", name)
		}
		ref := core.Resource{Source: "kubernetes", APIVersion: attachment.APIVersion, Kind: attachment.Kind, Name: name, UID: attachment.Metadata.UID}
		result.Resources = append(result.Resources, ref)
		result.Relationships = append(result.Relationships, inventory.DiscoveredRelationship{From: ref, To: volume.resource, Kind: "attached-to", Attribution: true})
		return nil
	}
	skip, checked := optional[csi.Driver]
	if !checked {
		skip, err = d.attachmentOptional(ctx, csi.Driver)
		if err == nil {
			optional[csi.Driver] = skip
		}
	}
	if skip {
		return lookupErr
	}
	followup, followErr := binding.Followup(name)
	if followErr == nil {
		result.Followups = append(result.Followups, followup)
	}
	return errors.Join(lookupErr, err, followErr)
}

func (d Discovery) attachmentOptional(ctx context.Context, driver string) (bool, error) {
	selector, _ := json.Marshal(map[string]string{"name": driver})
	query := "k8s:CSIDriver.v1.storage.k8s.io:" + string(selector)
	drivers, err := d.objects(ctx, query)
	if err != nil {
		return false, fmt.Errorf("CSI driver %s: %w", driver, err)
	}
	if len(drivers) == 0 {
		return false, nil
	}
	if len(drivers) != 1 || drivers[0].Metadata.Name != driver || drivers[0].Kind != "CSIDriver" || drivers[0].APIVersion != "storage.k8s.io/v1" {
		return false, fmt.Errorf("CSI driver %s identity could not be confirmed", driver)
	}
	required := drivers[0].Spec.AttachRequired
	return required != nil && !*required, nil
}
