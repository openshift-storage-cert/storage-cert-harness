package inventory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// RunLiveVMInventory creates two dedicated namespaces in an explicitly selected test cluster.
func RunLiveVMInventory(t *testing.T, discovery Discovery) {
	t.Helper()
	config, vmFile := os.Getenv("INVENTORY_LIVE_KUBECONFIG"), os.Getenv("INVENTORY_LIVE_VM")
	if config == "" || vmFile == "" {
		t.Skip("set INVENTORY_LIVE_KUBECONFIG and INVENTORY_LIVE_VM to run")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	oc := func(input []byte, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "oc", append([]string{"--kubeconfig", config}, args...)...)
		cmd.Stdin = bytes.NewReader(input)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("oc %v: %v: %s", args, err, stderr.String())
		}
		return strings.TrimSpace(string(out))
	}
	execution := fmt.Sprintf("inventory-%d", time.Now().UnixNano())
	kind := func(apiVersion, name string) schema.GroupVersionKind {
		return schema.FromAPIVersionAndKind(apiVersion, name)
	}
	resources := []Collection{
		{Kind: kind("v1", "Namespace"), Resource: "namespaces", Namespaced: false},
		{Kind: kind("v1", "ConfigMap"), Resource: "configmaps", Namespaced: true},
		{Kind: kind("v1", "ServiceAccount"), Resource: "serviceaccounts", Namespaced: true},
		{Kind: kind("v1", "Pod"), Resource: "pods", Namespaced: true},
		{Kind: kind("v1", "PersistentVolumeClaim"), Resource: "persistentvolumeclaims", Namespaced: true},
		{Kind: kind("v1", "PersistentVolume"), Resource: "persistentvolumes", Namespaced: false},
		{Kind: kind("storage.k8s.io/v1", "VolumeAttachment"), Resource: "volumeattachments", Namespaced: false},
		{Kind: kind("kubevirt.io/v1", "VirtualMachine"), Resource: "virtualmachines", Namespaced: true},
		{Kind: kind("kubevirt.io/v1", "VirtualMachineInstance"), Resource: "virtualmachineinstances", Namespaced: true},
		{Kind: kind("cdi.kubevirt.io/v1beta1", "DataVolume"), Resource: "datavolumes", Namespaced: true},
		{Kind: kind("cdi.kubevirt.io/v1beta1", "VolumeImportSource"), Resource: "volumeimportsources", Namespaced: true},
		{Kind: kind("policy/v1", "PodDisruptionBudget"), Resource: "poddisruptionbudgets", Namespaced: true},
		{Kind: kind("apps/v1", "ControllerRevision"), Resource: "controllerrevisions", Namespaced: true},
	}
	tracker, err := NewTracker(config)
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = resources
	ns := [2]string{execution + "-a", execution + "-b"}
	o, err := BeginExecution(ctx, tracker, execution, ns[:], discovery)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	if gaps := o.Inventory().Gaps; len(gaps) > 0 {
		t.Fatalf("baseline gaps: %v", gaps)
	}
	var expected [2][]string
	var vmNames [2]string
	for side := range ns {
		obj := map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": ns[side], "labels": map[string]string{ExecutionLabel: execution}}}
		data, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		id := oc(data, "create", "-f", "-", "-o", "jsonpath={.metadata.uid}")
		expected[side] = append(expected[side], id)
		t.Cleanup(func() {
			c, stop := context.WithTimeout(context.Background(), 90*time.Second)
			defer stop()
			cmd := exec.CommandContext(c, "oc", "--kubeconfig", config, "delete", "namespaces", "-l", ExecutionLabel+"="+execution, "--field-selector", "metadata.name="+ns[side], "--wait=true", "--timeout=80s")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("fixture cleanup: %v %s", err, out)
			}
		})
		vmNames[side] = oc(nil, "create", "-n", ns[side], "-f", vmFile, "-o", "jsonpath={.metadata.name}")
	}
	for side := range ns {
		name := ns[side]
		oc(nil, "wait", "--timeout=180s", "-n", name, "--for=create", "vmi/"+vmNames[side])
		oc(nil, "wait", "--timeout=180s", "-n", name, "--for=condition=Ready", "vmi/"+vmNames[side])
		expected[side] = append(expected[side], readLiveVMChain(t, oc, name, resources)...)
	}
	hasExpected := func(deletedA bool) bool {
		s := o.Inventory()
		if len(s.Gaps) > 0 {
			t.Fatalf("watch gaps: %v", s.Gaps)
		}
		current := uids(s.Survivors)
		history := uids(s.History)
		for side, ids := range expected {
			for i, id := range ids {
				present := slices.Contains(current, id)
				if !slices.Contains(history, id) || (deletedA && side == 0 && present) || (i == 0 && present != (!deletedA || side == 1)) {
					return false
				}
			}
		}
		return true
	}
	eventually(t, ctx, func() bool { return hasExpected(false) })
	time.Sleep(10 * time.Second)
	oc(nil, "delete", "ns", ns[0], "--wait=true", "--timeout=120s")
	eventually(t, ctx, func() bool { return hasExpected(true) })
	want := append([]string{expected[1][0]}, readLiveVMChain(t, oc, ns[1], resources)...)
	slices.Sort(want)
	eventually(t, ctx, func() bool { return slices.Equal(uids(o.Inventory().Survivors), want) })
	var report strings.Builder
	if err := o.Inventory().WriteReport(&report); err != nil {
		t.Fatal(err)
	}
	t.Logf("live mock TR finish\n%s", report.String())
}

// readLiveVMChain obtains current namespaced UIDs and the PV/attachment bindings directly from the API.
func readLiveVMChain(t *testing.T, oc func([]byte, ...string) string, namespace string, resources []Collection) []string {
	t.Helper()
	var ids []string
	for _, r := range resources {
		switch r.Kind.Kind {
		case "Namespace", "PersistentVolume", "VolumeAttachment":
			continue
		}
		names := strings.Fields(oc(nil, "get", r.Resource, "-n", namespace, "-o", "jsonpath={range .items[*]}{.metadata.uid}{' '}{end}"))
		switch r.Kind.Kind {
		case "VirtualMachine", "VirtualMachineInstance", "DataVolume", "PersistentVolumeClaim", "Pod":
			if len(names) == 0 {
				t.Fatalf("expected %s in %s", r.Kind.Kind, namespace)
			}
		}
		ids = append(ids, names...)
	}
	query := fmt.Sprintf("jsonpath={range .items[?(@.spec.claimRef.namespace=='%s')]}{.metadata.name}{' '}{end}", namespace)
	pvs := strings.Fields(oc(nil, "get", "pv", "-o", query))
	if len(pvs) == 0 {
		t.Fatal("no bound PV")
	}
	for _, pv := range pvs {
		ids = append(ids, oc(nil, "get", "pv", pv, "-o", "jsonpath={.metadata.uid}"))
		query := fmt.Sprintf("jsonpath={range .items[?(@.spec.source.persistentVolumeName=='%s')]}{.metadata.uid}{' '}{end}", pv)
		ids = append(ids, strings.Fields(oc(nil, "get", "volumeattachments", "-o", query))...)
	}
	return ids
}
