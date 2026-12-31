// Command watchstress runs the live density plan with concurrent off-scope watch traffic.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

const workloadNamespace = "pvc-density"

var namespaces = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

func object(kind, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": kind, "metadata": map[string]any{"name": name},
	}}
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run(ctx context.Context) (err error) {
	config := flag.String("kubeconfig", "", "cluster kubeconfig")
	harness := flag.String("harness", "bin/harness", "built harness binary")
	plan := flag.String("plan", "tests/teardown/watchstress/plan.yaml", "density plan")
	class := flag.String("storage-class", "", "storage class with Immediate binding and Delete reclaim policy")
	out := flag.String("output", "", "new directory for stress test artifacts")
	qps := flag.Int("noise-qps", 200, "maximum background mutations per second")
	flag.Parse()
	if *config == "" || *qps < 1 || *qps > 500 {
		return errors.New("provide -kubeconfig and a noise rate between 1 and 500")
	}
	cfg, err := kube.Config(*config)
	if err != nil {
		return err
	}
	cfg.QPS, cfg.Burst, cfg.Timeout = float32(*qps), 25, 8*time.Second
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	if *class == "" || *out == "" || strings.ContainsAny(*class, "\r\n") {
		return errors.New("provide -storage-class and -output")
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0700); err != nil {
		return err
	}
	if err := os.Mkdir(*out, 0700); err != nil {
		return err
	}
	s, err := client.Resource(schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}).Get(ctx, *class, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if s.Object["reclaimPolicy"] != "Delete" || s.Object["volumeBindingMode"] != "Immediate" {
		return fmt.Errorf("storage class %s must use Delete reclaim policy and Immediate binding", *class)
	}
	if _, err := client.Resource(namespaces).Get(ctx, workloadNamespace, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		return fmt.Errorf("namespace %s must be absent before the run (GET: %v)", workloadNamespace, err)
	}
	planData, err := os.ReadFile(*plan)
	if err != nil {
		return err
	}
	runPlan := filepath.Join(*out, "plan.yaml")
	if err := os.WriteFile(runPlan, planData, 0600); err != nil {
		return err
	}
	backend := filepath.Join(*out, "backend.yaml")
	if err := os.WriteFile(backend, []byte(fmt.Sprintf("schema_version: \"1\"\nbackends:\n  - name: stress\n    storage_class: %q\n", *class)), 0600); err != nil {
		return err
	}
	samples := filepath.Join(*out, "inventory")
	if err := os.Mkdir(samples, 0700); err != nil {
		return err
	}
	name := "watch-noise-" + uuid.NewString()[:12]
	ns, err := client.Resource(namespaces).Create(ctx, object("Namespace", name), metav1.CreateOptions{})
	if err != nil {
		return err
	}
	log.Printf("noise namespace=%s target=%d mutations/s storage_class=%s", name, *qps, *class)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		err = errors.Join(err, removeNamespace(cleanup, client, ns.GetName(), ns.GetUID()))
	}()

	targets, err := seedTraffic(ctx, client, ns.GetName())
	if err != nil {
		return err
	}
	warm, stopWarm := context.WithTimeout(ctx, 15*time.Second)
	defer stopWarm()
	traffic := startTraffic(ctx, targets)
	defer traffic.close()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for traffic.writes.Load() < int64(*qps/2+1) {
		select {
		case <-warm.Done():
			return fmt.Errorf("could not start sustained background traffic: %w", warm.Err())
		case <-ticker.C:
		}
	}
	before, started := traffic.writes.Load(), time.Now()
	cmd := exec.CommandContext(ctx, *harness, "run", "--catalog", "catalog.json", "--thresholds", "thresholds.json",
		"--plan", runPlan, "--backends", backend, "--backend", "stress", "--output", *out,
		"--workdir", filepath.Join(*out, "work"), "--no-attestations", "--skip-env", "--timeout", "50m",
		"--scenario", "watch-stress")
	cmd.Env = append(os.Environ(), "KUBECONFIG="+*config, "HARNESS_INVENTORY_SAMPLES="+samples)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 30 * time.Second
	progress, stopProgress := context.WithCancel(ctx)
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		reportTraffic(progress, traffic, before, started)
	}()
	cleanupDone := make(chan error, 1)
	go func() { cleanupDone <- cleanupAfterToolFailure(progress, client, *out, samples) }()
	runErr := cmd.Run()
	stopProgress()
	<-progressDone
	toolCleanupErr := <-cleanupDone
	applied, wall := traffic.writes.Load()-before, time.Since(started)
	traffic.close()
	rate := float64(applied) / wall.Seconds()
	log.Printf("background success=%d errors=%d duration=%s mean=%.1f writes/s", applied, traffic.failures.Load(), wall.Round(time.Second), rate)
	stats, statsErr := json.MarshalIndent(map[string]any{
		"namespace": ns.GetName(), "successful_writes": applied, "failed_writes": traffic.failures.Load(),
		"seconds": wall.Seconds(), "writes_per_second": rate,
	}, "", "  ")
	if statsErr == nil {
		statsErr = os.WriteFile(filepath.Join(*out, "noise.json"), stats, 0600)
	}
	testErr := errors.Join(assess(*out, samples, ns.GetName(), applied, wall, *qps), verifyWorkloadRemoved(client, samples))
	if testErr == nil {
		log.Print("inventory stress acceptance passed")
	}
	return errors.Join(runErr, testErr, statsErr, toolCleanupErr)
}

func reportTraffic(ctx context.Context, traffic *traffic, before int64, started time.Time) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			writes := traffic.writes.Load() - before
			log.Printf("background writes=%d errors=%d average=%.1f/s", writes, traffic.failures.Load(), float64(writes)/now.Sub(started).Seconds())
		}
	}
}

func cleanupAfterToolFailure(ctx context.Context, client dynamic.Interface, out, samples string) error {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			logs, err := os.ReadFile(filepath.Join(out, "run.log"))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !strings.Contains(string(logs), "kube-burner-ocp: run failed") || !strings.Contains(string(logs), "kube-burner-ocp: collected results") {
				continue
			}
			workload, err := ownedWorkload(ctx, client, samples)
			if ctx.Err() != nil {
				return nil
			}
			if err != nil || workload == nil || workload.GetDeletionTimestamp() != nil {
				return err
			}
			log.Printf("kube-burner exited with an error and left %s active; requesting deletion while inventory and noise are active", workload.GetName())
			return requestNamespaceDeletion(ctx, client, workload.GetName(), workload.GetUID())
		}
	}
}

func ownedWorkload(ctx context.Context, client dynamic.Interface, samples string) (*unstructured.Unstructured, error) {
	ns, err := client.Resource(namespaces).Get(ctx, workloadNamespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("check workload namespace cleanup: %w", err)
	}
	attempt := ns.GetLabels()["kube-burner.io/uuid"]
	entries, err := os.ReadDir(samples)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if attempt != "" && entry.Name() == "inventory-"+attempt+".jsonl" {
			return ns, nil
		}
	}
	return nil, fmt.Errorf("remaining namespace %s could not be attributed to this run", ns.GetName())
}

func verifyWorkloadRemoved(client dynamic.Interface, samples string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ns, err := ownedWorkload(ctx, client, samples)
	if err != nil || ns == nil {
		return err
	}
	log.Printf("harness left its workload namespace %s; removing UID %s after assessment", ns.GetName(), ns.GetUID())
	return errors.Join(errors.New("workload namespace survived harness cleanup"), removeNamespace(ctx, client, ns.GetName(), ns.GetUID()))
}

func requestNamespaceDeletion(ctx context.Context, client dynamic.Interface, name string, uid types.UID) error {
	err := client.Resource(namespaces).Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete namespace %s: %w", name, err)
	}
	return nil
}

func removeNamespace(ctx context.Context, client dynamic.Interface, name string, uid types.UID) error {
	if err := requestNamespaceDeletion(ctx, client, name, uid); err != nil {
		return err
	}
	ns := client.Resource(namespaces)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		current, err := ns.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || (err == nil && current.GetUID() != uid) {
			log.Printf("removed namespace %s", name)
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for noise namespace %s deletion: %w", name, ctx.Err())
		case <-ticker.C:
		}
	}
}

func assess(out, samples, noiseNS string, writes int64, wall time.Duration, qps int) error {
	raw, err := os.ReadFile(filepath.Join(out, "report.json"))
	if err != nil {
		return err
	}
	var report core.Report
	if err := json.Unmarshal(raw, &report); err != nil {
		return err
	}
	claims := map[types.UID]bool{}
	pods := map[types.UID]bool{}
	var cleanup core.CleanupResources
	for _, result := range report.Cleanup {
		if result.TR == "TR-STOR-006" {
			cleanup = result
		}
	}
	log.Printf("harness=%s cleanup=%s blockers=%d gaps=%d sample=%v", report.Status, cleanup.Status,
		len(cleanup.NotDeleted), len(cleanup.Unknown), cleanup.Unknown[:min(5, len(cleanup.Unknown))])
	if cleanup.ExecutionID != "" {
		if err := scanLedger(filepath.Join(samples, "inventory-"+cleanup.ExecutionID+".jsonl"), noiseNS, claims, pods); err != nil {
			return err
		}
	}
	log.Printf("ledger observed %d distinct workload PVCs and %d Pods", len(claims), len(pods))
	if cleanup.Status != core.CleanupStatusDeleted || len(cleanup.NotDeleted) != 0 || len(cleanup.Unknown) != 0 ||
		len(claims) != 1000 || len(pods) != 1000 || wall < 30*time.Second || float64(writes)/wall.Seconds() < float64(qps)/2 {
		return errors.New("inventory stress acceptance failed or did not reach full scale")
	}
	return nil
}

func scanLedger(path, noiseNS string, claims, pods map[types.UID]bool) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scan.Scan() {
		var sample struct{ Inventory k8s.Inventory }
		if err := json.Unmarshal(scan.Bytes(), &sample); err != nil {
			return err
		}
		for _, record := range sample.Inventory.History {
			key := record.Item.Key
			if key.Namespace == noiseNS || key.GVK.Kind == "Namespace" && key.Name == noiseNS {
				return fmt.Errorf("background object leaked into the attempt ledger: %v", key)
			}
			if key.Namespace == workloadNamespace {
				switch key.GVK.Kind {
				case "Pod":
					pods[key.UID] = true
				case "PersistentVolumeClaim":
					claims[key.UID] = true
				}
			}
		}
	}
	return scan.Err()
}
