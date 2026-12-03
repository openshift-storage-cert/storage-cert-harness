package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/report"
)

// Exercise the actual CLI, including report checkpointing/merge. Shorten only
// its per-execution clock in a temporary build; the parent remains live.
func TestMigrationTimeoutReport(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		file := filepath.Join(tmp, name)
		if err := os.WriteFile(file, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
		return file
	}
	read := func(file string) string {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	source := filepath.Join(root, "internal/orchestrator/orchestrator.go")
	const timeout = "const perTestTimeout = 2 * time.Hour"
	original := read(source)
	if strings.Count(original, timeout) != 1 {
		t.Fatal("locate the per-execution deadline for the temporary build")
	}
	replacement := write("orchestrator.go", strings.Replace(original, timeout, "const perTestTimeout = 2 * time.Second", 1))
	overlay, _ := json.Marshal(map[string]any{"Replace": map[string]string{source: replacement}})
	bin := filepath.Join(tmp, "harness")
	build := exec.CommandContext(t.Context(), "go", "build", "-mod=vendor", "-overlay", write("overlay.json", string(overlay)), "-o", bin, "./cmd/harness")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	plan := strings.Replace(read(filepath.Join(root, "plans/level3-customer-no-load-80.yaml")), "  TR-VIRT-004:\n", "  TR-VIRT-004:\n    worker_node: worker-2\n", 1)
	planPath := write("plan.yaml", plan)
	backend := write("backend.yaml", "schema_version: \"1\"\nbackends:\n  - name: netapp-fixture\n    storage_class: sc-iscsi\n")
	watcher := "7656beb6-d770-4ee1-b2d5-6ef19d60f2c2"
	files := filepath.Join(root, "internal/tools/kubeburnerocp/testdata/migration-readiness")
	var lists map[string][]json.RawMessage
	if err := json.Unmarshal([]byte(read(filepath.Join(files, "objects.json"))), &lists); err != nil {
		t.Fatal(err)
	}
	lists["persistentvolumeclaims"] = []json.RawMessage{json.RawMessage(`{"metadata":{"name":"import-target","uid":"current-pvc","namespace":"virt-migration"},"spec":{"accessModes":["ReadWriteMany"],"volumeMode":"Filesystem"},"status":{"phase":"Pending"}}`)}
	// Keep the obsolete importer's earlier FailedMount alongside this claim.
	lists["events"][0] = json.RawMessage(`{"metadata":{"name":"provision","uid":"event-uid","namespace":"virt-migration"},"type":"Warning","reason":"ProvisioningFailed","firstTimestamp":"2026-11-24T03:02:40Z","involvedObject":{"uid":"current-pvc"},"message":"ReadWriteMany Filesystem is unsupported private-fixture-data"}`)
	for kind, items := range lists {
		data, err := json.Marshal(map[string]any{"items": items})
		if err != nil {
			t.Fatal(err)
		}
		write(kind+".json", strings.ReplaceAll(string(data), `"watcher"`, fmt.Sprintf("%q", watcher)))
	}
	write("virtctl", "#!/bin/sh\nexit 0\n")
	write("oc", `#!/bin/sh
set -eu
[ "$2" != crd ] || exit 0
[ "$1" = get ] && [ "$2" = --raw ] || exit 1
read -r uuid < "$LAUNCH_ID"
route=${3%%\?*}
case "$route" in
/api/v1/namespaces/virt-migration)
	printf '{"metadata":{"name":"virt-migration","uid":"ns1","labels":{"kube-burner.io/test-name":"virt-migration","kube-burner.io/uuid":"%s","kube-burner.io/runid":"%s"}}}\n' "$uuid" "$WATCHER"
	exit 0 ;;
/apis/kubevirt.io/v1/namespaces/virt-migration/virtualmachines)
	selector="kube-burner.io%2Fuuid%3D$uuid%2Ckube-burner.io%2Frunid%3D$WATCHER%2Ckube-burner.io%2Fjob%3Dcreate-migrating-vms"
	case "&${3#*\?}&" in *"&labelSelector=$selector&"*) ;; *) exit 1 ;; esac ;;
/apis/kubevirt.io/v1/namespaces/virt-migration/virtualmachineinstances|\
/apis/cdi.kubevirt.io/v1beta1/namespaces/virt-migration/datavolumes|\
/api/v1/namespaces/virt-migration/persistentvolumeclaims|\
/api/v1/namespaces/virt-migration/pods|\
/api/v1/namespaces/virt-migration/events) ;;
*) echo NotFound >&2; exit 1 ;;
esac
exec /usr/bin/sed "s/benchmark/$uuid/g" "$FIXTURES/${route##*/}.json"
`)
	write("kube-burner-ocp", `#!/bin/sh
set -eu
echo "$*" > "$LAUNCH_ID.argv"
while [ "$1" != --uuid ]; do shift; done
echo "$2" > "$LAUNCH_ID"
echo "Creating virtualmachines latency watcher for create-migrating-vms using selector [kube-burner.io/runid=$WATCHER]" >&2
echo 'Triggering job: create-migrating-vms' >&2
echo 'Waiting up to 2h0m0s for actions to be completed in namespace virt-migration' >&2
if [ "$CASE" = stalled ]; then
	echo '[{"metricName":"jobSummary","passed":true,"jobConfig":{"name":"start-fresh"}}]' > jobSummary.json
	exec /bin/sleep 60
fi
echo 'Actions in namespace virt-migration completed' >&2
echo 'Triggering job: migrate-vms' >&2
printf '[{"metricName":"jobSummary","uuid":"%s","passed":true,"elapsedTime":%s,"jobConfig":{"name":"migrate-vms"}}]\n' "$2" "$CASE" > jobSummary.json
`)
	seen := map[string]bool{}
	run := func(label, scenario, mode, prior string) (core.Report, string) {
		t.Helper()
		work := filepath.Join(tmp, label, "work")
		out := filepath.Join(tmp, label, "report")
		args := []string{"run", "--catalog", filepath.Join(root, "catalog.json"), "--thresholds", filepath.Join(root, "thresholds.json"), "--plan", planPath, "--id", "TR-VIRT-004", "--backends", backend, "--backend", "netapp-fixture", "--scenario", scenario, "--workdir", work, "--output", out, "--no-attestations", "--skip-env"}
		if prior != "" {
			args = append(args, "--continue-from", prior, "--retry-failed")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		idFile := filepath.Join(tmp, label+"-uuid")
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = append(os.Environ(), "PATH="+tmp, "KUBECONFIG=/dev/null", "FIXTURES="+tmp, "CASE="+mode, "LAUNCH_ID="+idFile, "WATCHER="+watcher)
		log, err := cmd.CombinedOutput()
		if (err != nil) != (mode != "1") || ctx.Err() != nil {
			t.Fatalf("CLI %s: %v\n%s", label, err, log)
		}
		id := strings.TrimSpace(read(idFile))
		if _, err := uuid.Parse(id); err != nil || seen[id] {
			t.Fatalf("reused or invalid --uuid %s", id)
		}
		seen[id] = true
		for _, arg := range []string{"virt-migration", "--iterations 1", "--iteration-vms 50", "--worker-node worker-2", "--storage-class sc-iscsi", "--uuid " + id} {
			if !strings.Contains(read(idFile+".argv"), arg) {
				t.Fatalf("lost outbound %s", arg)
			}
		}
		file := filepath.Join(out, "report.json")
		rep, err := report.ReadJSON(file)
		if err != nil {
			t.Fatal(err)
		}
		var refs []string
		for _, e := range rep.Executions {
			if e.TR == "TR-VIRT-004" && e.Scenario == scenario {
				refs = e.Artifacts
			}
		}
		if len(refs) != 1 || !filepath.IsLocal(refs[0]) {
			t.Fatalf("wrong execution artifacts: %+v", rep.Executions)
		}
		data := read(filepath.Join(work, refs[0]))
		if mode == "stalled" {
			var d struct {
				UUID, Part, Scenario, TR string
				First                    map[string]struct{ UID, Reason string }   `json:"first_observed"`
				Latest                   *struct{ Objects []struct{ UID string } } `json:"latest_complete"`
				Child                    struct{ RunID string }
			}
			if err := json.Unmarshal([]byte(data), &d); err != nil {
				t.Fatal(err)
			}
			partMatches := slices.ContainsFunc(rep.Composition.Parts, func(p core.RunPart) bool { return p.PartID == d.Part })
			if d.UUID != id || !partMatches || d.Scenario != scenario || d.TR != "TR-VIRT-004" || d.Child.RunID != watcher ||
				d.Latest == nil || !slices.ContainsFunc(d.Latest.Objects, func(row struct{ UID string }) bool { return row.UID == "importer" }) ||
				d.First["Warning"].UID != "current-pvc" || d.First["Warning"].Reason != "ProvisioningFailed" ||
				strings.Contains(data, "old-importer") || strings.Contains(data, "private-fixture-data") {
				t.Fatalf("unattributed or incomplete timeout diagnostic: %s", data)
			}
			runLog := read(filepath.Join(out, "run.log"))
			if !strings.Contains(runLog, refs[0]) || !strings.Contains(runLog, "current-pvc") || !bytes.Contains(log, []byte("ProvisioningFailed")) || strings.Contains(runLog, "old-importer") {
				t.Fatal("diagnostic missing from run log")
			}
			items := map[string]bool{}
			for _, v := range rep.Verdicts {
				if v.TR != "TR-VIRT-004" || v.Scenario != scenario {
					continue
				}
				if v.Outcome != core.OutcomeFail || v.Reason != "test exceeded 2s limit" || v.Actual != "" || v.DurationS > 5 {
					t.Fatalf("timeout verdict: %+v", v)
				}
				items[v.Item] = true
			}
			if len(items) != 2 || !items["check:jobs_passed"] || !items["sla:total_migration_duration"] {
				t.Fatalf("timeout verdicts: %+v", rep.Verdicts)
			}
			if filepath.Base(refs[0]) != "migration-readiness.json" || !strings.Contains(read(filepath.Join(filepath.Dir(filepath.Join(work, refs[0])), "jobSummary.json")), "start-fresh") {
				t.Fatal("partial summary fixture missing")
			}
		} else if filepath.Base(refs[0]) != "jobSummary.json" || !strings.Contains(data, id) {
			t.Fatal("success/measurement control did not cite its own grading input")
		}
		return rep, file
	}
	fresh, _ := run("fresh", "no-load-80", "stalled", "")
	if len(fresh.Measurements) != 0 {
		t.Fatalf("invented migration duration: %+v", fresh.Measurements)
	}
	control, prior := run("healthy", "control", "1", "")
	if len(control.Measurements) != 1 || control.Measurements[0].Value != 1 {
		t.Fatal("healthy migration fixture lost its measurement")
	}
	failed, prior := run("measured", "no-load-80", "2000", prior)
	hasDuration := func(rep core.Report, scenario string, value float64) bool {
		return slices.ContainsFunc(rep.Measurements, func(m core.Measurement) bool {
			return m.TR == "TR-VIRT-004" && m.Scenario == scenario && m.Name == "total_migration_duration" && m.Unit == "s" && m.Value == value
		})
	}
	if !hasDuration(failed, "no-load-80", 2000) {
		t.Fatal("setup did not produce the prior SLA breach")
	}
	retry, _ := run("retry", "no-load-80", "stalled", prior)
	if !hasDuration(retry, "control", 1) {
		t.Fatal("retry erased the other scenario's measurement")
	}
	// Record the merge limitation independently of the timeout artifact assertions.
	t.Logf("continued report retains prior 2000 s for timed-out key: %t", hasDuration(retry, "no-load-80", 2000))
}
