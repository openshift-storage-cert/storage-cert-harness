// The Kubernetes input types deliberately decode only fields used for diagnosis.
// In particular a VM's cloud-init data, container env, annotations other than
// selected-node, and free-form messages have no path into the saved rows.
package kubeburnerocp

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	createJob   = "create-migrating-vms"
	labelPrefix = "kube-burner.io/"
	vmKind      = "VirtualMachine"
	vmiKind     = "VirtualMachineInstance"
	dvKind      = "DataVolume"
	pvcKind     = "PersistentVolumeClaim"
	podKind     = "Pod"
	eventKind   = "Event"
)

type objectRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	UID  string `json:"uid,omitempty"`
}

type ownerReference struct {
	objectRef
	Controller bool
}

type volumeRequest struct {
	AccessModes      []string `json:"access_modes,omitempty"`
	VolumeMode       string   `json:"volume_mode,omitempty"`
	StorageClassName string   `json:"storage_class,omitempty"`
}

// Go field names below match the API's lowerCamelCase keys on decode.
type apiStorage struct {
	AccessModes                  []string
	VolumeMode, StorageClassName string
}

func (s apiStorage) request() volumeRequest {
	var modes []string
	for _, mode := range s.AccessModes {
		switch mode {
		case "ReadWriteOnce", "ReadWriteMany", "ReadOnlyMany", "ReadWriteOncePod":
			if !slices.Contains(modes, mode) {
				modes = append(modes, mode)
			}
		}
	}
	return volumeRequest{modes, identifier(s.VolumeMode), identifier(s.StorageClassName)}
}

type dvSpec struct{ Storage, PVC *apiStorage }

func (s dvSpec) request() *volumeRequest {
	for _, src := range []*apiStorage{s.Storage, s.PVC} {
		if src != nil {
			r := src.request()
			return &r
		}
	}
	return nil
}

type apiVolume struct {
	DataVolume            struct{ Name string }
	PersistentVolumeClaim struct{ ClaimName string }
}

type apiCondition struct {
	Type, Status, Reason, Message, LastTransitionTime string
}
type apiContainer struct {
	State struct {
		Waiting    *struct{ Reason, Message string }
		Terminated *struct {
			Reason   string
			ExitCode int
		}
	}
}

type apiObject struct {
	Metadata struct {
		Name, UID, Namespace, CreationTimestamp string
		OwnerReferences                         []ownerReference
		Labels                                  map[string]string
		Annotations                             struct {
			SelectedNode string `json:"volume.kubernetes.io/selected-node"`
		}
	}
	Spec struct {
		apiStorage
		dvSpec
		VolumeName, NodeName string
		Volumes              []apiVolume
		Template             struct{ Spec struct{ Volumes []apiVolume } }
		DataVolumeTemplates  []struct {
			Metadata struct{ Name string }
			Spec     dvSpec
		}
	}
	Status struct {
		Phase, PrintableStatus, NodeName, Progress, ClaimName string
		Conditions                                            []apiCondition
		ContainerStatuses, InitContainerStatuses              []apiContainer
	}
	// Core v1 and events.k8s.io/v1 use different names for these fields.
	InvolvedObject, Regarding                                                                       objectRef
	Type, Reason, Message, Note, FirstTimestamp, LastTimestamp, EventTime, DeprecatedFirstTimestamp string
	Series                                                                                          struct{ LastObservedTime string }
}

type diskRef struct {
	Kind    string         `json:"kind"`
	Name    string         `json:"name"`
	Request *volumeRequest `json:"request,omitempty"`
}

type condition struct {
	Type    string   `json:"type"`
	Status  string   `json:"status,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	Changed string   `json:"changed,omitempty"`
	Terms   []string `json:"message_terms,omitempty"`
}

type resourceRow struct {
	objectRef
	Created         string         `json:"created,omitempty"`
	Phase           string         `json:"phase,omitempty"`
	PrintableStatus string         `json:"printable_status,omitempty"`
	Progress        string         `json:"progress,omitempty"`
	Node            string         `json:"node,omitempty"`
	SelectedNode    string         `json:"selected_node,omitempty"`
	PV              string         `json:"pv,omitempty"`
	ClaimName       string         `json:"claim_name,omitempty"`
	Volume          *volumeRequest `json:"volume,omitempty"`
	Disks           []diskRef      `json:"disks,omitempty"`
	Related         []string       `json:"related_uids,omitempty"`
	Regarding       *objectRef     `json:"regarding,omitempty"`
	Conditions      []condition    `json:"conditions,omitempty"`
	Containers      []condition    `json:"container_states,omitempty"`
	Ready           bool           `json:"-"`
	BlockReason     string         `json:"blocking_reason,omitempty"`
	SourceTime      string         `json:"source_time,omitempty"`
	Terms           []string       `json:"message_terms,omitempty"`
	OmittedDetails  int            `json:"omitted_details,omitempty"`
}

var identifierPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.%+-]{0,252}$`)

func identifier(s string) string {
	if identifierPattern.MatchString(s) {
		return s
	}
	return ""
}

func timestamp(s string) string {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format(time.RFC3339Nano)
	}
	return ""
}

func messageTerms(s string) []string {
	s = strings.ToLower(s)
	var terms []string
	for _, term := range []string{"NodeStageVolume", "multipath", "Multi-Attach", "WaitForFirstConsumer",
		"unbound", "insufficient", "quota", "affinity", "taint", "attach limit", "ImagePullBackOff",
		"ErrImagePull", "ReadWriteMany", "volumeMode", "Filesystem", "Block", "ProvisioningFailed"} {
		if strings.Contains(s, strings.ToLower(term)) {
			terms = append(terms, term)
		}
	}
	return terms
}

func (o *apiObject) row(kind string) *resourceRow {
	m, s := &o.Metadata, &o.Status
	r := &resourceRow{objectRef: objectRef{kind, identifier(m.Name), identifier(m.UID)},
		Created: timestamp(m.CreationTimestamp), Phase: identifier(s.Phase), PrintableStatus: identifier(s.PrintableStatus),
		Node: identifier(cmp.Or(s.NodeName, o.Spec.NodeName))}
	for _, c := range s.Conditions {
		v := condition{identifier(c.Type), identifier(c.Status), identifier(c.Reason), timestamp(c.LastTransitionTime), messageTerms(c.Message)}
		r.Conditions = append(r.Conditions, v)
		if c.Type == "Ready" {
			r.Ready = c.Status == "True"
		}
		if c.Status == "False" && (c.Type == "Ready" || c.Type == "PodScheduled" || c.Type == "Bound" || c.Type == "Running" || c.Type == "ContainersReady") {
			if r.BlockReason == "" || c.Type == "PodScheduled" {
				r.BlockReason, r.SourceTime, r.Terms = cmp.Or(v.Reason, v.Type+"False"), v.Changed, v.Terms
			}
		}
	}
	switch kind {
	case vmKind, vmiKind:
		if !r.Ready {
			r.BlockReason = cmp.Or(r.BlockReason, "ReadyUnknown")
		}
		for _, dv := range o.Spec.DataVolumeTemplates {
			r.addDisk(dvKind, dv.Metadata.Name, dv.Spec.request())
		}
		r.addVolumes(o.Spec.Template.Spec.Volumes)
		r.addVolumes(o.Spec.Volumes)
	case dvKind:
		r.Volume = o.Spec.dvSpec.request()
		r.Progress = identifier(s.Progress)
		r.ClaimName = cmp.Or(identifier(s.ClaimName), r.Name)
		if r.Phase == "Succeeded" && r.Ready {
			// CDI reports Running=False/Completed after a successful import.
			r.BlockReason, r.SourceTime, r.Terms = "", "", nil
		} else if r.Phase != "Succeeded" {
			r.BlockReason = cmp.Or(r.BlockReason, r.Phase, "PhaseUnknown")
		}
	case pvcKind:
		request := o.Spec.apiStorage.request()
		r.Volume = &request
		r.SelectedNode, r.PV = identifier(m.Annotations.SelectedNode), identifier(o.Spec.VolumeName)
		if r.Phase != "Bound" {
			r.BlockReason = cmp.Or(r.BlockReason, r.Phase, "PhaseUnknown")
		}
	case podKind:
		r.addVolumes(o.Spec.Volumes)
		for _, containers := range [][]apiContainer{s.InitContainerStatuses, s.ContainerStatuses} {
			for _, c := range containers {
				var state condition
				switch {
				case c.State.Waiting != nil:
					state = condition{Type: "Waiting", Reason: identifier(c.State.Waiting.Reason), Terms: messageTerms(c.State.Waiting.Message)}
				case c.State.Terminated != nil && c.State.Terminated.ExitCode != 0:
					state = condition{Type: "Terminated", Reason: identifier(c.State.Terminated.Reason)}
				default:
					continue
				}
				r.Containers = append(r.Containers, state)
				if r.BlockReason == "" || r.BlockReason == "ContainersNotReady" {
					r.BlockReason, r.Terms, r.SourceTime = cmp.Or(state.Reason, state.Type), state.Terms, ""
				}
			}
		}
		if r.Phase == "Pending" || r.Phase == "Failed" {
			r.BlockReason = cmp.Or(r.BlockReason, r.Phase)
		}
		if r.Phase == "Succeeded" {
			r.BlockReason = ""
		}
	case eventKind:
		r.Phase = identifier(o.Type)
		r.BlockReason = identifier(o.Reason)
		r.SourceTime = timestamp(cmp.Or(o.FirstTimestamp, o.DeprecatedFirstTimestamp, o.EventTime, o.LastTimestamp, o.Series.LastObservedTime))
		r.Terms = messageTerms(cmp.Or(o.Message, o.Note))
	}
	return r
}

func (r *resourceRow) addDisk(kind, name string, req *volumeRequest) {
	name = identifier(name)
	if name == "" {
		return
	}
	for _, d := range r.Disks {
		if d.Kind == kind && d.Name == name {
			return
		}
	}
	r.Disks = append(r.Disks, diskRef{kind, name, req})
}

func (r *resourceRow) addVolumes(vols []apiVolume) {
	for _, v := range vols {
		r.addDisk(dvKind, v.DataVolume.Name, nil)
		r.addDisk(pvcKind, v.PersistentVolumeClaim.ClaimName, nil)
	}
}

type readinessGraph struct {
	byUID  map[string]*resourceRow
	byName map[resourceName]*resourceRow
	// Objects referenced by a current VM/VMI or DV, including those without owner labels.
	referencedBy  map[resourceName][]string
	claimChildren map[string][]*apiObject // a CDI scratch/prime PVC can precede its owning PVC on the list
	observedUID   map[resourceName]string
	ambiguousUIDs map[string]bool
	rows          []*resourceRow // each row follows all of its Related UIDs
}
type resourceName struct{ kind, name string }

// Select a non-ready VM for targeted reads before paging through unrelated
// namespace objects. The full inventory still covers the other migrating VMs.
func (g *readinessGraph) blockedVM() *resourceRow {
	var vm *resourceRow
	for _, r := range g.byUID {
		if r.Kind == vmKind && !r.Ready && (vm == nil || r.Name < vm.Name) {
			vm = r
		}
	}
	return vm
}

func newReadinessGraph() *readinessGraph {
	return &readinessGraph{byUID: map[string]*resourceRow{}, byName: map[resourceName]*resourceRow{},
		referencedBy: map[resourceName][]string{}, claimChildren: map[string][]*apiObject{},
		observedUID: map[resourceName]string{}, ambiguousUIDs: map[string]bool{}}
}

func addUID(uids []string, uid string) []string {
	if !slices.Contains(uids, uid) {
		return append(uids, uid)
	}
	return uids
}

// A disk name can establish an ownerless dependency. A conflicting
// controller UID takes precedence even if another owner or disk matches.
func (g *readinessGraph) ownerLinks(kind string, o *apiObject) ([]string, bool) {
	if kind == vmKind || kind == eventKind {
		return nil, true // VMs use attempt labels and events use their involved-object UID.
	}
	var links []string
	for _, ref := range o.Metadata.OwnerReferences {
		owner := g.byUID[ref.UID]
		if owner != nil && owner.Kind == ref.Kind && (ref.Name == "" || ref.Name == owner.Name) {
			links = addUID(links, owner.UID)
		} else if kind == pvcKind && ref.Kind == pvcKind && owner == nil {
			g.claimChildren[ref.UID] = append(g.claimChildren[ref.UID], o)
			return nil, false
		} else if ref.Controller || (kind == dvKind && ref.Kind == vmKind) || (kind == pvcKind && ref.Kind == dvKind) {
			return nil, false
		}
	}
	return links, len(o.Metadata.OwnerReferences) == 0 || len(links) != 0
}

// Visit in dependency order (VM, VMI, DV, PVC, pod, event). Look up the UID
// of the current claim before attaching a pod or accepting an event.
func (g *readinessGraph) include(kind, uuid, runID string, o *apiObject) {
	m := &o.Metadata
	if m.Namespace != WorkloadVirtMigration || identifier(m.UID) == "" || identifier(m.Name) == "" {
		return
	}
	key := resourceName{kind, m.Name}
	if first := g.observedUID[key]; first == "" {
		g.observedUID[key] = m.UID
	} else if first != m.UID {
		// Check identity even if the replacement has a different owner.
		g.ambiguousUIDs[first], g.ambiguousUIDs[m.UID] = true, true
	}
	if g.byUID[m.UID] != nil || g.byName[key] != nil {
		return
	}
	links, verified := g.ownerLinks(kind, o)
	if !verified {
		return
	}
	switch kind {
	case vmKind:
		if m.Labels[labelPrefix+"uuid"] != uuid || m.Labels[labelPrefix+"runid"] != runID || m.Labels[labelPrefix+"job"] != createJob {
			return
		}
	case dvKind, pvcKind:
		for _, uid := range g.referencedBy[key] {
			links = addUID(links, uid)
		}
	case podKind:
		for _, v := range o.Spec.Volumes {
			if pvc := g.byName[resourceName{pvcKind, v.PersistentVolumeClaim.ClaimName}]; pvc != nil {
				links = addUID(links, pvc.UID)
			}
		}
	case eventKind:
		target := cmp.Or(o.InvolvedObject.UID, o.Regarding.UID)
		if g.byUID[target] == nil || (o.Type != "Warning" && o.Reason != "WaitForFirstConsumer") {
			return
		}
		links = []string{target}
	}
	if kind != vmKind && len(links) == 0 {
		return
	}
	r := o.row(kind)
	r.Related = links
	if kind == eventKind {
		r.Regarding = &g.byUID[links[0]].objectRef
	}
	g.byUID[r.UID], g.byName[key] = r, r
	g.rows = append(g.rows, r)
	for _, d := range r.Disks {
		if kind == vmKind || kind == vmiKind {
			k := resourceName{d.Kind, d.Name}
			g.referencedBy[k] = addUID(g.referencedBy[k], r.UID)
		}
	}
	if kind == dvKind {
		k := resourceName{pvcKind, r.ClaimName}
		g.referencedBy[k] = addUID(g.referencedBy[k], r.UID)
	}
	if kind == pvcKind {
		for _, child := range g.claimChildren[r.UID] {
			g.include(pvcKind, uuid, runID, child)
		}
		delete(g.claimChildren, r.UID)
	}
}

const (
	maxRows          = 64
	maxRowBytes      = 8 << 10
	maxSnapshotBytes = 96 << 10
)

func priority(r *resourceRow) int {
	switch {
	case r.Kind == eventKind && r.Phase == "Warning":
		return 0
	case r.BlockReason == "":
		return 8
	case r.Kind == podKind:
		return 1
	case r.Kind == pvcKind || r.Kind == eventKind:
		return 2
	case r.Kind == dvKind:
		return 3
	default:
		return 4
	}
}

// Keep a representative blocker together with its dependencies even when the
// namespace has more blocked objects than fit in the artifact.
func (g *readinessGraph) snapshot(s *readinessSample) {
	rows := make([]*resourceRow, 0, len(g.rows))
	for _, r := range g.rows {
		if g.ambiguousUIDs[r.UID] {
			if s.Errors[r.Kind] == "" {
				s.Errors[r.Kind] = "object UID changed between reads for " + r.Name
			}
			continue
		}
		// Parents precede their children, so one pass also excludes pods,
		// scratch claims and events reached through an ambiguous object.
		if slices.ContainsFunc(r.Related, func(uid string) bool { return g.ambiguousUIDs[uid] }) {
			g.ambiguousUIDs[r.UID] = true
			continue
		}
		rows = append(rows, r)
		if r.Kind == vmKind {
			s.VMs++
			if r.Ready {
				s.ReadyVMs++
			}
		}
	}
	slices.SortFunc(rows, func(a, b *resourceRow) int {
		return cmp.Or(cmp.Compare(priority(a), priority(b)), cmp.Compare(a.SourceTime, b.SourceTime), cmp.Compare(a.Name, b.Name), cmp.Compare(a.UID, b.UID))
	})
	// Visit the first blocker of each kind and its owning/consumed objects
	// first. Then fill the remaining space in severity order.
	var ordered []*resourceRow
	seen := map[string]bool{}
	var visit func(*resourceRow)
	visit = func(r *resourceRow) {
		if r == nil || seen[r.UID] {
			return
		}
		seen[r.UID] = true
		ordered = append(ordered, r)
		for _, uid := range r.Related {
			visit(g.byUID[uid])
		}
	}
	first := map[string]bool{}
	for _, r := range rows {
		if r.BlockReason != "" && !first[r.Kind] {
			first[r.Kind] = true
			visit(r)
		}
	}
	for _, r := range rows {
		visit(r)
	}
	size := 0
	for _, r := range ordered {
		if len(s.Objects) < maxRows {
			// Trim detail only after using all disk references to resolve UIDs.
			r.OmittedDetails += trimDetails(&r.Conditions, 6) + trimDetails(&r.Containers, 6) + trimDetails(&r.Disks, 8) + trimDetails(&r.Related, 12)
			b, _ := json.Marshal(r)
			if len(b) > maxRowBytes {
				r.OmittedDetails += trimDetails(&r.Conditions, 1) + trimDetails(&r.Containers, 1) + trimDetails(&r.Disks, 1) + trimDetails(&r.Related, 2)
				b, _ = json.Marshal(r)
			}
			if size+len(b) <= maxSnapshotBytes {
				s.Objects = append(s.Objects, r)
				size += len(b)
				continue
			}
		}
		s.Omitted[r.Kind]++
	}
}

func trimDetails[T any](items *[]T, limit int) int {
	removed := max(0, len(*items)-limit)
	*items = (*items)[:len(*items)-removed]
	return removed
}
