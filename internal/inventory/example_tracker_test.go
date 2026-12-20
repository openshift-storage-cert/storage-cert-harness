package k8s_test

import (
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/catalog"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	inventory "github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kb"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/orchestrator"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/plan"
	_ "github.com/openshift-storage-cert/storage-cert-harness/internal/tools/example"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

type trackerObject interface {
	metav1.Object
	runtime.Object
}

func TestExamplePlanFeedsExecutionLedger(t *testing.T) {
	fixtureDir := filepath.Join("testdata", "example-tracker")
	cat, err := catalog.Load(filepath.Join(fixtureDir, "catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Load(filepath.Join(fixtureDir, "plan.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	const runID = "tracker"
	coreGV := corev1.SchemeGroupVersion
	api := inventory.NewTrackerTestAPI(t, coreGV.WithKind("Namespace"), coreGV.WithKind("PersistentVolumeClaim"), coreGV.WithKind("PersistentVolume"), storagev1.SchemeGroupVersion.WithKind("VolumeAttachment"))
	const firstID, secondID = runID + "-ex006-1", runID + "-ex001-1"
	tracker := api.NewTracker(t)
	observer := tracker.StartAttempt(t, firstID, "example-"+runID)
	if initial := observer.Inventory(); len(initial.History) != 0 || len(initial.Gaps) != 0 {
		t.Fatalf("before TR: %+v", initial)
	}
	feed := func(event watch.EventType, kind schema.GroupVersionKind, obj trackerObject) {
		obj.GetObjectKind().SetGroupVersionKind(kind)
		api.Publish(t, event, obj)
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "example-" + runID, UID: "namespace-tracker", Labels: map[string]string{inventory.ExecutionLabel: firstID},
	}}
	claims := map[string]*corev1.PersistentVolumeClaim{}
	var lateAttachment *storagev1.VolumeAttachment
	stageSeen := make(map[string]bool)
	var second *inventory.ExecutionInventory
	var lateSeenDuringSecond bool
	secondNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "example-second", UID: "namespace-second", Labels: map[string]string{inventory.ExecutionLabel: secondID}}}
	feedStage := func(stage string, trs []core.TestRequirement) {
		if len(trs) != 1 {
			t.Errorf("unexpected TRs: %v", trs)
			return
		}
		if trs[0].ID == "EX-001" {
			switch stage {
			case "provision":
				second = tracker.StartAttempt(t, secondID, secondNS.Name)
				feed(watch.Added, coreGV.WithKind("Namespace"), secondNS)
			case "run":
				if !stageSeen["teardown"] || lateAttachment == nil || second == nil {
					t.Error("second TR started before first teardown")
					return
				}
				feed(watch.Added, storagev1.SchemeGroupVersion.WithKind("VolumeAttachment"), lateAttachment)
				lateSeenDuringSecond = waitForInventory(func() bool {
					a, b := observer.Inventory(), second.Inventory()
					return slices.ContainsFunc(a.Survivors, func(r inventory.Record) bool { return r.UID == string(lateAttachment.UID) }) && len(b.History) == 1 && b.History[0].UID == string(secondNS.UID)
				})
				api.CheckContinuousWatches(t, 2)
			}
			return
		}
		stageSeen[stage] = true
		if trs[0].ID != "EX-006" {
			t.Errorf("stage %s received unexpected TRs: %+v", stage, trs)
			return
		}
		switch stage {
		case "provision":
			feed(watch.Added, coreGV.WithKind("Namespace"), namespace)
			for _, name := range []string{"primary", "secondary"} {
				claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.Name, Name: "claim-" + name, UID: types.UID("claim-" + name),
				}}
				claims[name] = claim
				feed(watch.Added, corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim"), claim)
			}
		case "run":
			for _, name := range []string{"primary", "secondary"} {
				claim := claims[name]
				volumeName := "disk-" + name
				volume := &corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{Name: volumeName, UID: types.UID(volumeName)},
					Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{
						APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: claim.Namespace,
						Name: claim.Name, UID: claim.UID,
					}},
				}
				feed(watch.Added, corev1.SchemeGroupVersion.WithKind("PersistentVolume"), volume)
				observer.TrackFixture(t, volume)

				attachmentName := "attachment-" + name
				attachment := &storagev1.VolumeAttachment{
					ObjectMeta: metav1.ObjectMeta{Name: attachmentName, UID: types.UID(attachmentName)},
					Spec:       storagev1.VolumeAttachmentSpec{Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &volumeName}},
				}
				attachment.SetGroupVersionKind(storagev1.SchemeGroupVersion.WithKind("VolumeAttachment"))
				observer.TrackFixture(t, attachment)
				if name == "secondary" {
					lateAttachment = attachment
				} else {
					feed(watch.Added, storagev1.SchemeGroupVersion.WithKind("VolumeAttachment"), attachment)
				}
			}
		case "teardown":
			feed(watch.Deleted, coreGV.WithKind("PersistentVolumeClaim"), claims["primary"])
		}
	}

	all := kb.FromCatalog(cat)
	cfg := config.Config{Concurrency: p.Concurrency, Filter: p.Filter(), Overrides: p.Overrides, ReportMetrics: p.ReportMetrics}
	rc := &core.RunCtx{
		RunID:    runID,
		WorkDir:  t.TempDir(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		SetStage: feedStage,
	}
	result, err := orchestrator.Run(t.Context(), cfg, all, cat.Provenance, cat.SchemaVersion, rc)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != core.RunStatusComplete || len(result.Executions) != 2 || !lateSeenDuringSecond {
		t.Fatalf("example plan did not complete: status=%s executions=%+v", result.Status, result.Executions)
	}
	for _, execution := range result.Executions {
		if execution.State != core.ExecutionCompleted {
			t.Fatalf("incomplete execution: %+v", execution)
		}
	}
	if !slices.ContainsFunc(result.Measurements, func(m core.Measurement) bool { return m.TR == "EX-006" && m.Name == "sample_value" && m.Value == 8 }) {
		t.Fatalf("missing EX-006 plan measurement: %v", result.Measurements)
	}
	for _, stage := range []string{"preflight", "provision", "run", "collect", "parse", "teardown"} {
		if !stageSeen[stage] {
			t.Errorf("orchestrator never called tracker for stage %s", stage)
		}
	}

	// A final dependent for the second execution can arrive after the plan returns.
	secondClaim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim-primary", Namespace: secondNS.Name, UID: "claim-second"}}
	feed(watch.Added, coreGV.WithKind("PersistentVolumeClaim"), secondClaim)
	if !waitForInventory(func() bool { return len(second.Inventory().History) == 2 }) {
		t.Fatalf("second execution: %+v", second.Inventory())
	}
	b := second.Inventory()
	if len(b.Gaps) != 0 || len(b.Survivors) != 2 || b.Survivors[0].UID != string(secondClaim.UID) || b.Survivors[0].Evidence != "namespace namespace-second" || b.Survivors[1].UID != string(secondNS.UID) {
		t.Fatalf("second execution inventory: %+v", b)
	}
	api.CheckContinuousWatches(t, 2)
	observer.Close()
	snapshot := observer.Inventory()
	wantEvidence := map[string]string{
		"namespace-tracker":    "execution label",
		"claim-primary":        "namespace namespace-tracker",
		"claim-secondary":      "namespace namespace-tracker",
		"disk-primary":         "binding claim-primary",
		"disk-secondary":       "binding claim-secondary",
		"attachment-primary":   "binding disk-primary",
		"attachment-secondary": "binding disk-secondary",
	}
	gotEvidence := map[string]string{}
	for _, record := range snapshot.History {
		gotEvidence[string(record.UID)] = record.Evidence
		if record.DeleteObserved != (record.UID == "claim-primary") {
			t.Errorf("%s: unexpected deleted state %v", record.UID, record.DeleteObserved)
		}
	}
	if len(snapshot.History) != len(wantEvidence) || !maps.Equal(gotEvidence, wantEvidence) {
		t.Fatalf("history evidence: got %v, want %v", gotEvidence, wantEvidence)
	}
	if len(snapshot.Gaps) != 0 {
		t.Fatalf("unexpected inventory gaps: %v", snapshot.Gaps)
	}
	var survivors []string
	for _, r := range snapshot.Survivors {
		survivors = append(survivors, string(r.UID))
	}
	if !slices.Equal(survivors, []string{"attachment-primary", "attachment-secondary", "claim-secondary", "disk-primary", "disk-secondary", "namespace-tracker"}) {
		t.Fatalf("unexpected survivors: %v", survivors)
	}

	var output strings.Builder
	if err := snapshot.WriteReport(&output); err != nil {
		t.Fatal(err)
	}
	t.Logf("EX-006 tracker inventory:\n%s", output.String())
	wantReport, err := os.ReadFile(filepath.Join(fixtureDir, "inventory.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if output.String() != string(wantReport) {
		t.Fatalf("unexpected tracker inventory:\n%s", output.String())
	}
}

func TestRepeatedTRUsesExecutionID(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("testdata", "example-tracker", "catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	const trID = "EX-006"
	cfg := config.Config{Concurrency: 1, Filter: config.Filter{IDs: []string{trID}}, Overrides: map[string]map[string]any{trID: {"sample_value": 8}}}
	trs := kb.FromCatalog(cat)
	nsKind := corev1.SchemeGroupVersion.WithKind("Namespace")
	claimKind := corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim")
	pvKind := corev1.SchemeGroupVersion.WithKind("PersistentVolume")
	api := inventory.NewTrackerTestAPI(t, nsKind, claimKind, pvKind)
	firstID, secondID := "plan-a-ex006-1", "plan-b-ex006-1"
	tracker := api.NewTracker(t)
	observer := tracker.StartAttempt(t, firstID, "example-plan-a")
	// The second attempt must exclude this UID even if it receives a later update.
	old := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "existing", UID: "existing", Labels: map[string]string{inventory.ExecutionLabel: secondID}}}
	old.SetGroupVersionKind(nsKind)
	api.Publish(t, watch.Added, old)
	var second *inventory.ExecutionInventory
	var latePV *corev1.PersistentVolume
	for _, run := range []struct{ plan, id string }{{"plan-a", firstID}, {"plan-b", secondID}} {
		if run.id == secondID {
			second = tracker.StartAttempt(t, secondID, "example-plan-b", old.Name)
			api.Publish(t, watch.Modified, old)
		}
		ns := "example-" + run.plan
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "disk", UID: types.UID(run.plan + "-claim")}}
		pvc.SetGroupVersionKind(claimKind)
		rc := &core.RunCtx{RunID: run.plan, WorkDir: t.TempDir(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), SetStage: func(stage string, executing []core.TestRequirement) {
			if len(executing) != 1 || executing[0].ID != trID {
				t.Errorf("unexpected TRs %v", executing)
				return
			}
			switch stage {
			case "provision":
				root := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, UID: types.UID(ns), Labels: map[string]string{inventory.ExecutionLabel: run.id}}}
				root.SetGroupVersionKind(nsKind)
				api.Publish(t, watch.Added, root)
				api.Publish(t, watch.Added, pvc)
			case "run":
				if run.id == secondID {
					api.Publish(t, watch.Added, latePV)
				}
			case "teardown":
				if run.id == firstID {
					api.Publish(t, watch.Deleted, pvc)
					latePV = &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "late-disk", UID: "first-plan-pv"}, Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{UID: pvc.UID, Name: pvc.Name, Namespace: pvc.Namespace}}}
					latePV.SetGroupVersionKind(pvKind)
					observer.TrackFixture(t, latePV)
				}
			}
		}}
		result, err := orchestrator.Run(t.Context(), cfg, trs, cat.Provenance, cat.SchemaVersion, rc)
		if err != nil {
			t.Fatal(err)
		}
		if result.RunID != run.plan || len(result.Executions) != 1 || result.Executions[0].TR != trID || result.Executions[0].State != core.ExecutionCompleted {
			t.Fatalf("unexpected execution for %s: %+v", run.plan, result.Executions)
		}
		if run.id == firstID {
			if !waitForInventory(func() bool { s := observer.Inventory(); return len(s.History) == 2 && len(s.Survivors) == 1 }) {
				t.Fatal("first execution did not observe claim deletion")
			}
		}
	}
	if !waitForInventory(func() bool {
		a, b := observer.Inventory(), second.Inventory()
		return len(a.History) == 3 && len(b.History) == 2 && len(a.Gaps) == 0 && len(b.Gaps) == 0
	}) {
		t.Fatalf("late PV: first=%+v second=%+v", observer.Inventory(), second.Inventory())
	}
	api.CheckContinuousWatches(t, 3)
	for _, check := range []struct {
		id       string
		snapshot inventory.Inventory
		states   map[types.UID]bool
	}{
		{firstID, observer.Inventory(), map[types.UID]bool{"example-plan-a": false, "plan-a-claim": true, "first-plan-pv": false}},
		{secondID, second.Inventory(), map[types.UID]bool{"example-plan-b": false, "plan-b-claim": false}},
	} {
		got := map[types.UID]bool{}
		for _, r := range check.snapshot.History {
			got[types.UID(r.UID)] = r.DeleteObserved
			if r.UID == "first-plan-pv" && r.Evidence != "binding plan-a-claim" {
				t.Errorf("wrong parent for late PV: %s", r.Evidence)
			}
		}
		if len(check.snapshot.Gaps) > 0 || !maps.Equal(got, check.states) {
			t.Fatalf("%s history=%v gaps=%v", check.id, got, check.snapshot.Gaps)
		}
		var output strings.Builder
		if err := check.snapshot.WriteReport(&output); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s (%s)\n%s", trID, check.id, output.String())
	}
}

func waitForInventory(ready func() bool) bool {
	deadline := time.Now().Add(10 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
	return true
}
