package inventory

import (
	"fmt"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type relationshipRule struct {
	apply func(*Object, runtime.Object) error
}

func ruleFor[T apiObject](extract func(*Object, T)) relationshipRule {
	return relationshipRule{
		apply: func(obj *Object, source runtime.Object) error {
			typed, ok := source.(T)
			if !ok {
				return fmt.Errorf("unexpected Go type %T for %s", source, obj.GroupVersionKind())
			}
			extract(obj, typed)
			return nil
		},
	}
}

var relationshipRules = map[schema.GroupVersionKind]relationshipRule{
	snapshotKind: ruleFor(func(obj *Object, s *snapshotv1.VolumeSnapshot) {
		if s.Status != nil && s.Status.BoundVolumeSnapshotContentName != nil {
			obj.boundVolume = *s.Status.BoundVolumeSnapshotContentName
		}
	}),
	claimKind: ruleFor(func(obj *Object, claim *corev1.PersistentVolumeClaim) {
		obj.boundVolume = claim.Spec.VolumeName
	}),
	podKind:        ruleFor(addPodRelationships),
	volumeKind:     ruleFor(addVolumeRelationships),
	attachmentKind: ruleFor(addAttachmentRelationships),
	contentKind:    ruleFor(addContentRelationships),
}

func interpretFields(obj *Object) error {
	if rule, ok := relationshipRules[obj.GroupVersionKind()]; ok {
		if obj.data == nil {
			return nil
		}
		return rule.apply(obj, obj.data)
	}
	return nil
}

func addPodRelationships(obj *Object, pod *corev1.Pod) {
	obj.node = pod.Spec.NodeName
	for _, volume := range pod.Spec.Volumes {
		claim := volume.PersistentVolumeClaim
		if claim == nil || claim.ClaimName == "" {
			continue
		}
		ref := corev1.ObjectReference{Namespace: pod.Namespace, Name: claim.ClaimName}
		ref.SetGroupVersionKind(claimKind)
		obj.addRelationship(Relationship{Target: ref, Match: MatchByUniqueName, Consumption: true})
	}
}

func addVolumeRelationships(obj *Object, pv *corev1.PersistentVolume) {
	if pv.Spec.CSI != nil {
		obj.driver = pv.Spec.CSI.Driver
		obj.handle = pv.Spec.CSI.VolumeHandle
	}
	obj.bindTo(claimKind, pv.Spec.ClaimRef, MatchByUID)
}

func addAttachmentRelationships(obj *Object, attachment *storagev1.VolumeAttachment) {
	obj.node = attachment.Spec.NodeName
	obj.driver = attachment.Spec.Attacher
	if name := attachment.Spec.Source.PersistentVolumeName; name != nil {
		obj.bindTo(volumeKind, &corev1.ObjectReference{Name: *name}, MatchByUniqueName)
	}
}

func addContentRelationships(obj *Object, content *snapshotv1.VolumeSnapshotContent) {
	obj.bindTo(snapshotKind, &content.Spec.VolumeSnapshotRef, MatchByUID)
}

func (o *Object) bindTo(kind schema.GroupVersionKind, ref *corev1.ObjectReference, match MatchMode) {
	if ref == nil || ref.Name == "" {
		return
	}
	target := *ref
	target.SetGroupVersionKind(kind)
	if match == MatchByUID && target.UID == "" {
		match = MatchByUniqueName
	}
	o.addRelationship(Relationship{Target: target, Match: match})
}
