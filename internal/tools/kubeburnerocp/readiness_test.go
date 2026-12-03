package kubeburnerocp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type fixtureAPI struct {
	lists                  map[string][]json.RawMessage
	namespace, uuid, runID string
	denied                 string
	replace                bool
	namespaceReads         int
}

func newFixtureAPI(t *testing.T) *fixtureAPI {
	t.Helper()
	b, err := os.ReadFile("testdata/migration-readiness/objects.json")
	if err != nil {
		t.Fatal(err)
	}
	f := &fixtureAPI{namespace: "ns1", uuid: "benchmark", runID: "watcher"}
	if err := json.Unmarshal(b, &f.lists); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixtureAPI) read(ctx context.Context, request string, limit int) ([]byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if request == "/api/v1/namespaces/virt-migration" {
		f.namespaceReads++
		uid := f.namespace
		if f.replace && f.namespaceReads%2 == 0 {
			uid = "replacement"
		}
		b := []byte(fmt.Sprintf(`{"metadata":{"name":"virt-migration","uid":%q,"labels":{"kube-burner.io/test-name":"virt-migration","kube-burner.io/uuid":%q,"kube-burner.io/runid":%q}}}`, uid, f.uuid, f.runID))
		return b, len(b), nil
	}
	u, err := url.ParseRequestURI(request)
	if err != nil {
		return nil, 0, err
	}
	switch u.Path {
	case "/apis/kubevirt.io/v1/namespaces/virt-migration/virtualmachines",
		"/apis/kubevirt.io/v1/namespaces/virt-migration/virtualmachineinstances",
		"/apis/cdi.kubevirt.io/v1beta1/namespaces/virt-migration/datavolumes",
		"/api/v1/namespaces/virt-migration/persistentvolumeclaims",
		"/api/v1/namespaces/virt-migration/pods",
		"/api/v1/namespaces/virt-migration/events":
	default:
		return nil, 0, errors.New("NotFound")
	}
	kind := path.Base(u.Path)
	if _, ok := f.lists[kind]; !ok {
		return nil, 0, errors.New("NotFound")
	}
	if kind == f.denied {
		return nil, 0, errors.New("Forbidden")
	}
	values := u.Query()
	if kind == "virtualmachines" {
		labels := strings.Split(values.Get("labelSelector"), ",")
		slices.Sort(labels)
		want := []string{"kube-burner.io/job=create-migrating-vms", "kube-burner.io/runid=" + f.runID, "kube-burner.io/uuid=" + f.uuid}
		if !slices.Equal(labels, want) {
			return nil, 0, errors.New("incorrect VM label selector")
		}
	}
	// Deliberately return foreign VMs. The client still has to verify labels.
	var items []json.RawMessage
	field := values.Get("fieldSelector")
	for _, raw := range f.lists[kind] {
		if field == "" {
			items = append(items, raw)
			continue
		}
		var obj struct {
			Metadata       struct{ Name string }
			InvolvedObject struct{ UID string }
			Status         struct{ Phase string }
			Type, Reason   string
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, 0, err
		}
		switch {
		case strings.HasPrefix(field, "metadata.name=") && strings.TrimPrefix(field, "metadata.name=") != obj.Metadata.Name,
			strings.HasPrefix(field, "involvedObject.uid=") && strings.TrimPrefix(field, "involvedObject.uid=") != obj.InvolvedObject.UID,
			field == "type=Warning" && obj.Type != "Warning":
			continue
		case field == "reason=WaitForFirstConsumer" && obj.Reason != "WaitForFirstConsumer",
			field == "status.phase=Running" && obj.Status.Phase != "Running",
			field == "status.phase=Succeeded" && obj.Status.Phase != "Succeeded",
			strings.Contains(field, "phase!=") && (obj.Status.Phase == "Running" || obj.Status.Phase == "Succeeded"):
			continue
		}
		items = append(items, raw)
	}
	size, _ := strconv.Atoi(values.Get("limit"))
	start, _ := strconv.Atoi(values.Get("continue"))
	end := min(len(items), start+size)
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	page := map[string]any{"metadata": map[string]string{"continue": next}, "items": append([]json.RawMessage{}, items[start:end]...)}
	b, err := json.Marshal(page)
	if len(b) > limit {
		return nil, limit, errResponseLimit
	}
	return b, len(b), err
}

func sampleFixture(t *testing.T, f *fixtureAPI, pinned string, p childProgress) (*readinessSample, *identityError) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return captureReadiness(ctx, f.read, "benchmark", pinned, p)
}

func openDiagnostic(t *testing.T, filename string) (readinessDiagnostic, string) {
	t.Helper()
	b, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	var d readinessDiagnostic
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	return d, string(b)
}

func rowsByUID(s *readinessSample) map[string]*resourceRow {
	rows := map[string]*resourceRow{}
	for _, row := range s.Objects {
		rows[row.UID] = row
	}
	return rows
}

func TestReadinessKeepsBlockedChainAndFirstWarning(t *testing.T) {
	api := newFixtureAPI(t)
	// The stale launcher's volume and its non-controlling owner both match.
	api.lists["pods"] = append(api.lists["pods"], json.RawMessage(`{"metadata":{"name":"obsolete-launcher","uid":"old-launcher","namespace":"virt-migration","ownerReferences":[{"kind":"VirtualMachine","uid":"vm1"},{"kind":"VirtualMachineInstance","name":"migrating-1","uid":"old-vmi","controller":true}]},"spec":{"volumes":[{"persistentVolumeClaim":{"claimName":"import-target"}}]},"status":{"phase":"Pending"}}`))
	for i := range 250 {
		api.lists["pods"] = append(api.lists["pods"], json.RawMessage(fmt.Sprintf(`{"metadata":{"uid":"p%d","name":"healthy-%d","namespace":"virt-migration","ownerReferences":[{"kind":"VirtualMachineInstance","uid":"vmi1"}]},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}`, i, i)))
	}
	child := childProgress{RunID: api.runID, Subphase: "unknown"}
	d := readinessDiagnostic{UUID: api.uuid, Child: child, First: map[string]blocker{}}
	filename := filepath.Join(t.TempDir(), readinessFile)
	capture := func(pinned string) readinessDiagnostic {
		t.Helper()
		s, e := sampleFixture(t, api, pinned, child)
		d.retain(s, e)
		if err := d.save(filename); err != nil {
			t.Fatal(err)
		}
		saved, raw := openDiagnostic(t, filename)
		for _, unwanted := range []string{"private-fixture-data", "old-pvc", "old-importer", "old-launcher", "foreign-vm", "load-vm", "stale-event"} {
			if strings.Contains(raw, unwanted) {
				t.Fatalf("diagnostic includes %q", unwanted)
			}
		}
		if len(raw) > 256<<10 {
			t.Fatalf("diagnostic is %d bytes", len(raw))
		}
		return saved
	}
	saved := capture("")
	s := saved.Latest
	if s == nil || s.VMs != 1 || s.ReadyVMs != 0 || s.Omitted[podKind] == 0 || len(s.Objects) > maxRows || s.InputBytes > maxSampleBytes || api.namespaceReads != 2 {
		t.Fatalf("unexpected complete snapshot %+v", s)
	}
	rows := rowsByUID(s)
	for _, id := range []string{"vm1", "vmi1", "dv1", "current-pvc", "importer", "event1", "event2"} {
		if rows[id] == nil {
			t.Fatalf("missing related UID %s", id)
		}
	}
	pvc, dv, vm, pod := rows["current-pvc"], rows["dv1"], rows["vm1"], rows["importer"]
	if pvc.SelectedNode != "worker-2" || pvc.PV != "pv-iscsi" || pvc.Volume.VolumeMode != "Block" || !slices.Contains(pvc.Volume.AccessModes, "ReadWriteMany") ||
		dv.Volume.VolumeMode != "" || !slices.Contains(dv.Volume.AccessModes, "ReadWriteMany") || dv.Progress != "7.0%" || vm.Disks[0].Request.StorageClassName != "sc-iscsi" ||
		!slices.Contains(pvc.Related, dv.UID) || !slices.Contains(dv.Related, vm.UID) || !slices.Contains(pod.Related, pvc.UID) || !slices.Contains(rows["vmi1"].Related, vm.UID) {
		t.Fatalf("lost dependency or volume details: %+v %+v %+v %+v", vm, dv, pvc, pod)
	}
	if pod.Conditions[0].Reason != "Unschedulable" || !slices.Contains(pod.Conditions[0].Terms, "insufficient") || rows["event2"].Regarding.UID != pod.UID ||
		rows["event2"].BlockReason != "FailedScheduling" || pod.Containers[0].Reason != "ContainerCreating" {
		t.Fatalf("lost scheduling evidence %+v, %+v", pod, rows["event2"])
	}
	first := saved.First["Warning"]
	if first.UID != pvc.UID || first.Reason != "FailedMount" || first.ObservedAt.IsZero() || first.SourceTime != "2026-11-24T03:02:40Z" || !slices.Contains(first.Terms, "multipath") {
		t.Fatalf("first warning: %+v", first)
	}
	api.lists["pods"], api.lists["events"] = nil, nil
	saved = capture("ns1")
	lastComplete := saved.Latest.ObservedAt
	if saved.First["Warning"].ObservedAt != first.ObservedAt || saved.First[podKind].UID != "importer" || saved.Latest.VMs != 1 || saved.Latest.ReadyVMs != 0 {
		t.Fatal("ephemeral evidence lost")
	}
	for _, r := range saved.Latest.Objects {
		if r.Kind == podKind || r.Kind == eventKind {
			t.Fatalf("expired object still marked current: %+v", r)
		}
	}
	api.denied = "virtualmachineinstances"
	saved = capture("ns1")
	if saved.Partial == nil || saved.Partial.Errors[api.denied] != "Forbidden" || saved.Latest.ObservedAt != lastComplete {
		t.Fatal("partial replaced complete evidence")
	}
	api.replace = true
	saved = capture("ns1")
	if saved.IdentityError == nil || saved.IdentityError.ObservedUID != "replacement" || saved.Latest.ObservedAt != lastComplete || saved.First["Warning"].UID != pvc.UID || saved.Partial.Errors[api.denied] != "Forbidden" {
		t.Fatal("namespace replacement discarded earlier evidence")
	}
}

func TestReadinessMissingDataVolumeAPI(t *testing.T) {
	api := newFixtureAPI(t)
	delete(api.lists, "datavolumes")
	s, e := sampleFixture(t, api, "", childProgress{RunID: api.runID})
	if e != nil || s == nil {
		t.Fatalf("namespace verification failed: %+v", e)
	}
	d := readinessDiagnostic{First: map[string]blocker{}}
	d.retain(s, nil)
	if d.Latest != nil || d.Partial != s || s.Errors["datavolumes"] != "NotFound" || s.Errors["datavolumes metadata.name=root"] != "NotFound" || s.VMs != 1 {
		t.Fatalf("missing CDI endpoint did not produce a partial diagnostic: %+v", s)
	}
}

func TestReadinessCompletedAndBlockedDataVolumes(t *testing.T) {
	api := newFixtureAPI(t)
	api.lists["datavolumes"] = append(api.lists["datavolumes"], json.RawMessage(`{"metadata":{"name":"already-imported","uid":"done","namespace":"virt-migration","ownerReferences":[{"kind":"VirtualMachine","uid":"vm1","controller":true}]},"status":{"phase":"Succeeded","conditions":[{"type":"Ready","status":"True"},{"type":"Running","status":"False","reason":"Completed"}]}}`))
	s, e := sampleFixture(t, api, "", childProgress{RunID: api.runID})
	if e != nil || s == nil || len(s.Errors) != 0 {
		t.Fatalf("incomplete sample: %+v %+v", s, e)
	}
	d := readinessDiagnostic{First: map[string]blocker{}}
	d.retain(s, nil)
	done := rowsByUID(s)["done"]
	if done == nil || !done.Ready || done.BlockReason != "" || !slices.ContainsFunc(done.Conditions, func(c condition) bool {
		return c.Type == "Running" && c.Status == "False" && c.Reason == "Completed"
	}) {
		t.Fatalf("completed disk lost its condition or was classified as blocked: %+v", done)
	}
	if b := d.First[dvKind]; b.UID != "dv1" || b.Reason != "ImportInProgress" {
		t.Fatalf("first DataVolume blocker: %+v", b)
	}
}

func TestReadinessRejectsUnverifiedNamespace(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*fixtureAPI)
		uid    string
		reads  int
	}{
		{"stale labels", func(a *fixtureAPI) { a.uuid = "old" }, "ns1", 1},
		{"changed during sample", func(a *fixtureAPI) { a.replace = true }, "replacement", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFixtureAPI(t)
			tc.mutate(api)
			s, e := sampleFixture(t, api, "", childProgress{RunID: "watcher"})
			if s != nil || e == nil || e.ObservedUID != tc.uid || e.ObservedAt.IsZero() || api.namespaceReads != tc.reads {
				t.Fatalf("rows from an unverified namespace: %+v %+v", s, e)
			}
			d := readinessDiagnostic{UUID: "benchmark", Namespace: WorkloadVirtMigration}
			d.retain(s, e)
			file := filepath.Join(t.TempDir(), readinessFile)
			if err := d.save(file); err != nil {
				t.Fatal(err)
			}
			saved, _ := openDiagnostic(t, file)
			if saved.UUID != "benchmark" || saved.IdentityError.ExpectedRunID != "watcher" || saved.Latest != nil || saved.Partial != nil || len(saved.First) != 0 {
				t.Fatalf("unverified rows published: %+v", saved)
			}
		})
	}
}

func TestReadinessClaimOwnershipAndReplacement(t *testing.T) {
	api := newFixtureAPI(t)
	// This VM is observed first and has no disks yet. The other VM's prime
	// claim must resolve by owner UID, regardless of the broader LIST order.
	api.lists["virtualmachines"] = append(api.lists["virtualmachines"], json.RawMessage(`{"metadata":{"name":"aaa","uid":"vm2","namespace":"virt-migration","labels":{"kube-burner.io/uuid":"benchmark","kube-burner.io/runid":"watcher","kube-burner.io/job":"create-migrating-vms"}}}`))
	prime := json.RawMessage(`{"metadata":{"name":"prime","uid":"prime-uid","namespace":"virt-migration","ownerReferences":[{"kind":"PersistentVolumeClaim","uid":"current-pvc"}]}}`)
	api.lists["persistentvolumeclaims"] = append([]json.RawMessage{prime}, api.lists["persistentvolumeclaims"]...)
	api.lists["pods"][0] = bytes.ReplaceAll(api.lists["pods"][0], []byte("import-target"), []byte("prime"))
	s, e := sampleFixture(t, api, "", childProgress{RunID: "watcher"})
	if e != nil || s == nil || !slices.ContainsFunc(s.Objects, func(r *resourceRow) bool { return r.UID == "importer" && slices.Contains(r.Related, "prime-uid") }) {
		t.Fatalf("lost importer behind prime claim: %+v %+v", s, e)
	}

	api = newFixtureAPI(t)
	api.lists["virtualmachines"] = append(api.lists["virtualmachines"], json.RawMessage(`{"metadata":{"name":"second","uid":"other-vm","namespace":"virt-migration","labels":{"kube-burner.io/uuid":"benchmark","kube-burner.io/runid":"watcher","kube-burner.io/job":"create-migrating-vms"}},"spec":{"template":{"spec":{"volumes":[{"persistentVolumeClaim":{"claimName":"other"}}]}}},"status":{"conditions":[{"type":"Ready","status":"True"}]}}`))
	api.lists["persistentvolumeclaims"] = append(api.lists["persistentvolumeclaims"], prime, json.RawMessage(`{"metadata":{"name":"other","uid":"stable-pvc","namespace":"virt-migration"},"status":{"phase":"Pending"}}`))
	api.lists["events"] = append(api.lists["events"], json.RawMessage(`{"metadata":{"name":"other-warning","uid":"stable-warning","namespace":"virt-migration"},"type":"Warning","reason":"ProvisioningFailed","involvedObject":{"uid":"stable-pvc"}}`))
	get := func(ctx context.Context, request string, limit int) ([]byte, int, error) {
		b, n, err := api.read(ctx, request, limit)
		u, _ := url.ParseRequestURI(request)
		if path.Base(u.Path) == "persistentvolumeclaims" && u.Query().Get("fieldSelector") == "" {
			b = bytes.Replace(b, []byte(`"uid":"current-pvc"`), []byte(`"uid":"another-pvc"`), 1)
		}
		return b, n, err
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, e = captureReadiness(ctx, get, "benchmark", "ns1", childProgress{RunID: "watcher"})
	if e != nil || s == nil || !strings.Contains(s.Errors[pvcKind], "import-target") || s.VMs != 2 || s.ReadyVMs != 1 || api.namespaceReads != 2 {
		t.Fatalf("lost VM counts or the claim replacement: %+v %+v", s, e)
	}
	rows := rowsByUID(s)
	for _, uid := range []string{"current-pvc", "another-pvc", "prime-uid", "importer", "event1", "event2"} {
		if rows[uid] != nil {
			t.Fatalf("retained row from an ambiguous chain: %+v", rows[uid])
		}
	}
	d := readinessDiagnostic{First: map[string]blocker{}}
	d.retain(s, nil)
	if d.Partial != s || d.Latest != nil || rows["stable-pvc"] == nil || rows["stable-warning"] == nil ||
		d.First["Warning"].UID != "stable-pvc" || d.First["Warning"].Reason != "ProvisioningFailed" {
		t.Fatalf("lost the independent claim and Warning: %+v", d)
	}
}

func TestReadinessChildWaitMarkers(t *testing.T) {
	p := &progressObserver{state: childProgress{Subphase: "unknown", Markers: map[string]time.Time{}}, iterations: 3, perIteration: 5, wake: make(chan struct{}, 1)}
	stream := markerStream{progress: p}
	for _, chunk := range []string{`msg="Creating virtualmachines latency watcher for create-migrating-vms using selector [kube-burner.io/run`,
		"id=12345678-1234-1234-1234-123456789abc]\"\n", "Triggering job: create-migrating-vms\n"} {
		_, _ = stream.Write([]byte(chunk))
	}
	if p.snapshot().DueVMs != nil || p.snapshot().RunID != "12345678-1234-1234-1234-123456789abc" {
		t.Fatal("iteration inferred before a wait or split watcher output lost")
	}
	const wait = "Waiting up to 2h0m0s for actions to be completed in namespace virt-migration"
	p.observe(wait)
	api := newFixtureAPI(t)
	api.lists["virtualmachines"] = nil
	child := p.snapshot()
	child.RunID = api.runID
	s, e := sampleFixture(t, api, "", child)
	if e != nil || len(s.Errors) > 0 || s.VMs != 0 || s.Subphase != "unknown" || *s.DueVMs != 5 {
		t.Fatalf("empty LIST %+v %+v", s, e)
	}
	p.observe("Error listing VirtualMachine in virt-migration: Forbidden private-fixture-data")
	api.denied = "virtualmachines"
	child = p.snapshot()
	child.RunID = api.runID
	s, _ = sampleFixture(t, api, "ns1", child)
	if s.Errors["virtualmachines"] != "Forbidden" || child.APIError != "Forbidden" || child.Markers["vm_list_error"].IsZero() {
		t.Fatal("diagnostic and child LIST errors missing")
	}
	p.observe("Actions in namespace virt-migration completed")
	p.observe(wait)
	if *p.snapshot().DueVMs != 10 {
		t.Fatalf("second wait: %+v", p.snapshot())
	}
	p.observe("Actions in namespace virt-migration completed")
	p.observe("Verifying created objects")
	p.observe("Executing foreground hook: [./check.sh check_vm_running private-fixture-data]")
	child = p.snapshot()
	child.RunID = api.runID
	api.denied = ""
	for i := range 10 {
		api.lists["virtualmachines"] = append(api.lists["virtualmachines"], json.RawMessage(fmt.Sprintf(`{"metadata":{"name":"ready-%d","uid":"vm-%d","namespace":"virt-migration","labels":{"kube-burner.io/uuid":"benchmark","kube-burner.io/runid":"watcher","kube-burner.io/job":"create-migrating-vms"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}}`, i, i)))
	}
	s, _ = sampleFixture(t, api, "ns1", child)
	b, _ := json.Marshal(child)
	if s.Subphase != "guest_ssh_hook" || s.ReadyVMs != *s.DueVMs || child.Markers["wait_completion"].IsZero() || child.Markers["object_verification"].IsZero() || bytes.Contains(b, []byte("private-fixture-data")) {
		t.Fatalf("post-wait evidence: %s %+v", b, s)
	}
	p.observe("Triggering job: remove-affinity-rule")
	p.observe("Triggering job: migrate-vms")
	if p.snapshot().Job != "migrate-vms" || p.snapshot().Markers["remove-affinity-rule"].IsZero() {
		t.Fatal("missing later job trigger")
	}
}

func TestReadinessSampleBudget(t *testing.T) {
	api := newFixtureAPI(t)
	get := func(ctx context.Context, request string, limit int) ([]byte, int, error) {
		if request == nsPath {
			return api.read(ctx, request, limit)
		}
		<-ctx.Done()
		return nil, 0, ctx.Err()
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	s, e := captureReadiness(ctx, get, api.uuid, "", childProgress{RunID: api.runID})
	if time.Since(start) > time.Second || e != nil || s == nil || !strings.Contains(s.Errors["virtualmachines"], "deadline") || api.namespaceReads != 2 {
		t.Fatalf("sample failed to reserve final identity check: %+v %+v", s, e)
	}
}

func TestReadinessFallbackStopsAfterCreate(t *testing.T) {
	for _, timing := range []string{"before", "during"} {
		t.Run(timing, func(t *testing.T) {
			api := newFixtureAPI(t)
			child := childProgress{RunID: api.runID, Subphase: "unknown", Markers: map[string]time.Time{}}
			old, e := sampleFixture(t, api, "", child)
			if e != nil || old == nil || len(old.Errors) != 0 {
				t.Fatalf("initial sample: %+v %+v", old, e)
			}
			p := &progressObserver{state: child, wake: make(chan struct{}, 1)}
			if timing == "before" {
				p.observe("Triggering job: create-load-vms")
			}
			p.signal()
			get := func(ctx context.Context, request string, limit int) ([]byte, int, error) {
				if timing == "before" {
					t.Fatal("started a sample after the create job")
				}
				if strings.Contains(request, "/virtualmachines?") {
					p.observe("Triggering job: migrate-vms")
				}
				return api.read(ctx, request, limit)
			}
			d := readinessDiagnostic{UUID: api.uuid, First: map[string]blocker{}, Latest: old}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			monitorReadiness(ctx, p, &d, get, func() { t.Fatal("published a sample across a later job") })
			if d.Latest != old || d.Partial != nil || d.IdentityError != nil {
				t.Fatal("lost the verified create snapshot")
			}
		})
	}
}

func TestReadinessCapsCLIResponse(t *testing.T) {
	dir := t.TempDir()
	writeReadinessStub(t, dir, "oc", `/usr/bin/head -c 1000000 /dev/zero
exec /bin/sleep 30`)
	t.Setenv("PATH", dir)
	start := time.Now()
	b, n, err := kubeReadPage(t.Context(), nsPath, 8192)
	if err == nil || err.Error() != "response byte limit" || b != nil || n > 8192 || time.Since(start) > 2*time.Second {
		t.Fatalf("response escaped budget: %d %v", n, err)
	}
}

func TestReadinessByteLimitedListsPreserveTargetedClaim(t *testing.T) {
	api := newFixtureAPI(t)
	charged := 0
	get := func(ctx context.Context, request string, limit int) ([]byte, int, error) {
		u, _ := url.ParseRequestURI(request)
		field := u.Query().Get("fieldSelector")
		if request == nsPath || path.Base(u.Path) == "virtualmachines" || strings.HasPrefix(field, "metadata.name=") || strings.HasPrefix(field, "involvedObject.uid=") {
			b, n, err := api.read(ctx, request, limit)
			charged += n
			return b, n, err
		}
		// A full page of unrelated objects, with another page outstanding.
		// Padding represents API fields outside the diagnostic projection.
		b := []byte(`{"metadata":{"continue":"next"},"items":[]}`)
		if limit < len(b) {
			return nil, 0, errors.New("response byte limit")
		}
		b = append(b, bytes.Repeat([]byte(" "), limit-len(b))...)
		charged += len(b)
		return b, len(b), nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, e := captureReadiness(ctx, get, "benchmark", "", childProgress{RunID: "watcher"})
	if e != nil || s == nil || len(s.Errors) == 0 || charged != s.InputBytes || charged > maxSampleBytes || api.namespaceReads != 2 {
		t.Fatalf("input limits or identity checks failed: bytes=%d sample=%+v identity=%+v", charged, s, e)
	}
	d := readinessDiagnostic{First: map[string]blocker{}}
	d.retain(s, nil)
	if d.Latest != nil || d.Partial == nil || d.First["Warning"].UID != "current-pvc" || d.First["Warning"].Reason != "FailedMount" {
		t.Fatalf("bounded broad reads lost targeted evidence: %+v", d)
	}
}

func writeReadinessStub(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// A short inner --timeout drives the fallback sample without a create trigger.
// Block the next namespace read, then make the child exit or cancel the parent.
func TestReadinessJoinsLiveReads(t *testing.T) {
	for _, stop := range []string{"success", "cancel"} {
		t.Run(stop, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CAPTURE_DIR", dir)
			t.Setenv("PATH", dir)
			writeReadinessStub(t, dir, "oc", `case "$3" in
/api/v1/namespaces/virt-migration)
	if [ -f "$CAPTURE_DIR/migration-readiness.json" ]; then
		echo "$$" > "$CAPTURE_DIR/in-flight"
		exec /bin/sleep 30
	fi
	read -r uuid < "$CAPTURE_DIR/uuid"
	echo verified >> "$CAPTURE_DIR/namespace-reads"
	printf '{"metadata":{"name":"virt-migration","uid":"ns","labels":{"kube-burner.io/test-name":"virt-migration","kube-burner.io/uuid":"%s","kube-burner.io/runid":"12345678-1234-1234-1234-123456789abc"}}}\n' "$uuid" ;;
*) echo '{"items":[]}' ;;
esac`)
			writeReadinessStub(t, dir, "child", `[ "$1" = --timeout ]
budget="$2"
while [ "$1" != --uuid ]; do shift; done
echo "$2" > "$CAPTURE_DIR/uuid"
echo 'Creating virtualmachines latency watcher for create-migrating-vms using selector [kube-burner.io/runid=12345678-1234-1234-1234-123456789abc]'
if [ "$STOP" = cancel ]; then exec /bin/sleep "$budget"; fi
exec /usr/bin/timeout "$budget" /bin/sh -c 'while [ ! -s "$CAPTURE_DIR/in-flight" ]; do /bin/sleep 0.01; done'`)
			t.Setenv("STOP", stop)
			// Without the inner budget the first fallback fires after 3 s,
			// well after the child's own 1 s deadline.
			ctx, cancel := context.WithTimeout(t.Context(), 24*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(dir, "child"), "--timeout", "1s")
			cmd.Dir, cmd.Stdout, cmd.Stderr = dir, io.Discard, io.Discard
			tr := core.TestRequirement{ID: "TR-VIRT-004", Params: map[string]any{"timeout": "1s"}}
			var refs []string
			rc := &core.RunCtx{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), RecordArtifacts: func(_ []core.TestRequirement, files []string) { refs = files }}
			result := make(chan error, 1)
			go func() { result <- runMigration(ctx, rc, tr, cmd) }()
			var pid int
			end := time.Now().Add(2 * time.Second)
			for time.Now().Before(end) {
				if b, err := os.ReadFile(filepath.Join(dir, "in-flight")); err == nil {
					pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
					if pid > 0 {
						break
					}
				}
				time.Sleep(5 * time.Millisecond)
			}
			if pid == 0 {
				cancel()
				<-result
				t.Fatal("short deadline never reached a second read")
			}
			reads, err := os.ReadFile(filepath.Join(dir, "namespace-reads"))
			if err != nil || strings.Count(string(reads), "verified\n") != 2 {
				t.Fatalf("expected opening and closing namespace reads before child exit: %q, %v", reads, err)
			}
			if stop == "cancel" {
				cancel()
			}
			select {
			case err := <-result:
				if (err != nil) != (stop == "cancel") || (len(refs) > 0) != (stop == "cancel") {
					t.Fatalf("child result %v refs=%v", err, refs)
				}
			case <-time.After(time.Second):
				t.Fatal("runner did not join promptly")
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("cluster client %d still running", pid)
			}
			d, _ := openDiagnostic(t, filepath.Join(dir, readinessFile))
			if d.Latest == nil || d.Latest.NamespaceUID != "ns" {
				t.Fatal("last complete sample lost on exit")
			}
		})
	}
}
