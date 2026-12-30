package k8s_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/discovery"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
)

// scaleKinds mimics one kubevirt-shaped workload namespace: 11 namespaced
// objects plus the Namespace root make 12 ledger records per namespace.
var scaleKinds = []string{
	"VirtualMachine", "VirtualMachineInstance", "DataVolume", "PersistentVolumeClaim",
	"Pod", "ServiceAccount", "ConfigMap", "Secret", "RoleBinding",
	"PodDisruptionBudget", "ControllerRevision",
}

// scaleGVKs maps each scale kind to its real group; kubeObject hardcodes the
// core group, which would make every CRD and grouped kind unmatchable.
var scaleGVKs = map[string]schema.GroupVersionKind{
	"VirtualMachine":         {Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachine"},
	"VirtualMachineInstance": {Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstance"},
	"DataVolume":             {Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataVolume"},
	"PersistentVolumeClaim":  {Version: "v1", Kind: "PersistentVolumeClaim"},
	"Pod":                    {Version: "v1", Kind: "Pod"},
	"ServiceAccount":         {Version: "v1", Kind: "ServiceAccount"},
	"ConfigMap":              {Version: "v1", Kind: "ConfigMap"},
	"Secret":                 {Version: "v1", Kind: "Secret"},
	"RoleBinding":            {Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "RoleBinding"},
	"PodDisruptionBudget":    {Group: "policy", Version: "v1", Kind: "PodDisruptionBudget"},
	"ControllerRevision":     {Group: "apps", Version: "v1", Kind: "ControllerRevision"},
}

func scaleObject(kind, namespace, name, uid string, spec map[string]any) *unstructured.Unstructured {
	item := kubeObject(kind, namespace, name, uid, spec)
	item.SetGroupVersionKind(scaleGVKs[kind])
	return item
}

// TestInventoryScaleBaseline measures the per-scope watcher design at scale:
// readiness-gate wall-clock (client rate limiter dominates), API request
// counts, peak concurrent watch streams, teardown wait, and ledger size.
// These are the "before" numbers for the constant-stream tracker redesign.
// At the production rate limit (QPS 5) the 10s/30s per-request timeouts
// expire inside the limiter queue, so gap records are EXPECTED and recorded
// as a metric, not an assertion failure. SCALE_NAMESPACES sets the namespace
// count (default 2 keeps CI fast); SCALE_QPS overrides the client rate limit
// (default: unset, production-faithful); SCALE_OUTPUT, when set, receives a
// JSON summary. The fixture never closes watch streams, so re-watch churn is
// not measured here.
func TestInventoryScaleBaseline(t *testing.T) {
	namespaces := 2
	if raw := os.Getenv("SCALE_NAMESPACES"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			t.Fatalf("invalid SCALE_NAMESPACES %q: %v", raw, err)
		}
		namespaces = n
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Minute)
	defer cancel()

	gate := make(chan struct{})
	close(gate)
	api := newKubeFixture(t, gate)
	const id = "scale-attempt"
	cfg, err := kube.Config(api.config)
	if err != nil {
		t.Fatal(err)
	}
	// Mirror OpenCluster's client budget: QPS 50 / burst 100. The lazy pod
	// GETs of one discovery pass are rate-limited too, so the budget directly
	// bounds first-pass duration at N namespaces.
	cfg.QPS = max(cfg.QPS, 50)
	cfg.Burst = max(cfg.Burst, 100)
	if raw := os.Getenv("SCALE_QPS"); raw != "" {
		qps, err := strconv.ParseFloat(raw, 32)
		if err != nil || qps <= 0 {
			t.Fatalf("invalid SCALE_QPS %q: %v", raw, err)
		}
		cfg.QPS = float32(qps)
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	metaClient, err := metadata.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	factory := discovery.Factory{}
	tracker := k8s.NewTracker(client, metaClient, api.mapper, factory.Projector(), kube.ExecutionLabel)

	names := make([]string, namespaces)
	for i := range names {
		names[i] = fmt.Sprintf("scale-%d", i+1)
	}

	// Production always passes kinds from DiscoverWorkloadKinds; a zero
	// WorkloadDiscovery would silently register NO collection scopes.
	workloads, err := k8s.DiscoverWorkloadKinds(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	// The cluster starts empty; the workload arrives after the gate, like the
	// real tool creating namespaces and objects mid-run.
	start := time.Now()
	execution, err := k8s.BeginExecution(ctx, tracker, id, names, factory, "", workloads)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()
	gateElapsed := time.Since(start)
	gateGaps := len(execution.Inventory().Gaps)
	gateLists, gateGets, gateWatches, gatePeak := api.requestStats()

	publishSet := func(action watch.EventType) {
		for _, ns := range names {
			for _, kind := range scaleKinds {
				item := scaleObject(kind, ns, scaleName(kind, ns), scaleName(kind, ns)+"-uid", nil)
				item.SetLabels(map[string]string{kube.ExecutionLabel: id})
				api.publish(action, item)
			}
			root := kubeObject("Namespace", "", ns, ns+"-ns-uid", nil)
			root.SetLabels(map[string]string{kube.ExecutionLabel: id})
			api.publish(action, root)
		}
	}

	populateStart := time.Now()
	publishSet(watch.Added)
	waitDeadline := time.Now().Add(2*time.Minute + time.Duration(namespaces)*8*time.Second)
	for {
		got := len(execution.Inventory().History)
		if got == 12*namespaces {
			break
		}
		if time.Now().After(waitDeadline) {
			inv := execution.Inventory()
			lists, gets, watches, peak := api.requestStats()
			var sample []string
			for _, r := range inv.History {
				if len(sample) == 8 {
					break
				}
				sample = append(sample, fmt.Sprintf("%s/%s", r.Item.Key.GVK.Kind, r.Item.Key.Name))
			}
			t.Fatalf("observed %d of %d records after %s; requests list=%d get=%d watch=%d peak=%d; gap records=%d; gaps=%v; sample=%v",
				got, 12*namespaces, time.Since(populateStart).Round(time.Second),
				lists, gets, watches, peak, len(inv.Gaps), slices.Clone(inv.Gaps[:min(len(inv.Gaps), 6)]), sample)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	populateElapsed := time.Since(populateStart)

	churnStart := time.Now()
	for round := 1; round <= 3; round++ {
		for _, ns := range names {
			name := scaleName("VirtualMachineInstance", ns)
			item := kubeObject("VirtualMachineInstance", ns, name, name+"-uid", map[string]any{"phase": fmt.Sprintf("churn-%d", round)})
			item.SetGroupVersionKind(scaleGVKs["VirtualMachineInstance"])
			item.SetLabels(map[string]string{kube.ExecutionLabel: id})
			api.publish(watch.Modified, item)
		}
		time.Sleep(50 * time.Millisecond)
	}
	churnElapsed := time.Since(churnStart)

	cleanStart := time.Now()
	publishSet(watch.Deleted)
	cleanTimeout := 45*time.Second + time.Duration(namespaces)*150*time.Millisecond
	cleanCtx, cleanCancel := context.WithTimeout(ctx, cleanTimeout)
	result, err := execution.WaitClean(cleanCtx)
	cleanCancel()
	cleanElapsed := time.Since(cleanStart)
	if err != nil {
		inv := execution.Inventory()
		var alive []string
		for _, r := range inv.History {
			if r.Item.State != core.StateDeleted {
				alive = append(alive, fmt.Sprintf("%s/%s:%s", r.Item.Key.GVK.Kind, r.Item.Key.Name, r.Item.Key.UID))
			}
		}
		var gapSample []string
		for _, g := range inv.Gaps {
			if len(gapSample) == 4 {
				break
			}
			gapSample = append(gapSample, g)
		}
		t.Fatalf("WaitClean after %s: %v; alive=%d %v; gaps=%d %v; notDeleted=%d",
			cleanElapsed.Round(time.Second), err,
			len(alive), alive[:min(len(alive), 10)], len(inv.Gaps), gapSample, len(result.NotDeleted))
	}
	if len(result.NotDeleted) != 0 {
		t.Fatalf("cleanup incomplete: notDeleted=%d", len(result.NotDeleted))
	}
	if got := len(execution.Inventory().History); got != 12*namespaces {
		t.Fatalf("history has %d records, want %d", got, 12*namespaces)
	}

	lists, gets, watches, peak := api.requestStats()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	summary := map[string]any{
		"namespaces":         namespaces,
		"records":            12 * namespaces,
		"gate_seconds":       gateElapsed.Seconds(),
		"gate_requests":      gateLists + gateGets + gateWatches,
		"gate_list_requests": gateLists,
		"gate_get_requests":  gateGets,
		"gate_watch_streams": gateWatches,
		"gate_gap_records":   gateGaps,
		"peak_watch_streams": max(peak, gatePeak),
		"populate_seconds":   populateElapsed.Seconds(),
		"churn_seconds":      churnElapsed.Seconds(),
		"clean_seconds":      cleanElapsed.Seconds(),
		"final_gap_records":  len(result.Gaps),
		"total_list":         lists,
		"total_get":          gets,
		"total_watch":        watches,
		"heap_alloc_mb":      float64(mem.HeapAlloc) / 1e6,
	}
	blob, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("SCALE BASELINE %d namespaces: %s", namespaces, blob)
	if path := os.Getenv("SCALE_OUTPUT"); path != "" {
		if err := os.WriteFile(path, blob, 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
}

func scaleName(kind, namespace string) string {
	return strings.ToLower(kind) + "-" + namespace
}
