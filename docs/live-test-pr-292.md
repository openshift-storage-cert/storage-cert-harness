# Live test guide for PR #292

Temporary: remove this file before merging.

This PR changes how results are graded, so each test below checks the verdict,
not only that the workload ran.

| Test | Cluster impact | Proves |
| --- | --- | --- |
| 1. Reduced scale, matching thresholds | Creates and deletes a few VMs and PVCs | Plan + thresholds file control the scale |
| 2. Reduced scale, stock thresholds | 10 small PVCs | No matching bar means `skip`, never `pass` |
| 3. Changed evidence | None (replay) | The original false pass is gone; failures stay `fail` |
| 4. Node drain | **Drains one worker** | Only the test VMs are counted |
| 5. Smoke plan | Nine small workloads | No regression in the normal workflow |

## Setup

You need a cluster that meets [cluster-requirements.md](cluster-requirements.md),
RWX storage (for migration and drain), `podman`, `oc`, `jq`, `yq` and Go. Run
everything from the root of this branch, in one `bash` shell:

```sh
export KUBECONFIG=/path/to/kubeconfig
export BACKENDS=/path/to/backends.yaml   # see backends.example.yaml
export BACKEND=my-backend                # a name defined in that file

make build
make image-build-local
export HARNESS_IMAGE="$(cat work/local-image-ref)"

T=work/pr292
mkdir -p "$T"
verdicts() { jq -r '.verdicts[] | [.tr, .item, .outcome, .reason] | @tsv' "$1/report.json"; }
live() { RUN_DIR="$T/$2" THRESHOLDS="$3" bash ci/scripts/run-harness/run-plan.sh run "$T/$1.yaml"; }
```

`work/` is ignored by git. Live runs take the shared smoke lease on the cluster,
so they do not overlap with other smoke runs. A run whose verdicts include a
`fail` or `error` may exit nonzero; read the verdicts either way.

## Test 1: reduced scale with matching thresholds

Write a small plan and a thresholds file whose bars have the same counts:

```sh
cat > "$T/small.yaml" <<'YAML'
schema_version: "1"
name: pr292-small
concurrency: 1
select:
  ids: [TR-STOR-006, TR-VIRT-001, TR-VIRT-004, TR-VIRT-018, TR-VIRT-019, TR-VIRT-027]
overrides:
  TR-STOR-006: {workload: pvc-density, iterations: 10, claim_size: 256Mi}
  TR-VIRT-001: {num_vms: 3}
  TR-VIRT-004: {workload: virt-migration, concurrency: 2, iterations: 1}
  TR-VIRT-018: {iteration_clones: 3, use_snapshot: true}
  TR-VIRT-019:
    workload: virt-parallel
    vms: 3
    initial_vms: 3
    increment: 0
    data_volume_count: 1
    max_iterations: 1
  TR-VIRT-027: {snapshot_count: 3, replicas: 1}
YAML

jq '
  def rescale($id; $key; $from; $to):
    (.test_requirements[] | select(.id == $id).sla[] | select(.when[$key]? == $from).when[$key]) = $to;
  rescale("TR-STOR-006"; "iterations"; 1000; 10)
  | rescale("TR-VIRT-001"; "num_vms"; 100; 3)
  | rescale("TR-VIRT-004"; "concurrency"; 20; 2)
  | rescale("TR-VIRT-008"; "num_vms"; 50; 3)
  | rescale("TR-VIRT-018"; "iteration_clones"; 100; 3)
  | rescale("TR-VIRT-019"; "vms"; 20; 3)
  | rescale("TR-VIRT-027"; "snapshot_count"; 250; 3)
  | (.test_requirements[] | select(.id == "TR-VIRT-027").sla[].value) = 3
' thresholds.json > "$T/small-thresholds.json"

bin/harness validate --catalog catalog.json --thresholds "$T/small-thresholds.json"
live small 1-small "$T/small-thresholds.json"
verdicts "$T/1-small"
```

Expected:

- No verdict is `error`, and none says `no threshold bar`.
- `check:pvc-1000-bound` is `pass` and its reason ends with
  `(observed iterations=10)`. The id still says 1000 because it comes from the
  catalog.
- TR-VIRT-004 `check:jobs_passed` is `pass` and reports `concurrency=2`.
- TR-VIRT-019 `check:parallel-lifecycle-20` and TR-VIRT-027
  `native:jobs_passed` are `pass`.
- An `sla:` verdict of `fail` means the storage was slower than the bar. That is
  still correct grading.

Also confirm the migration evidence the grader relies on. The unit-test fixture
for this is synthetic, so a real run is the only proof:

```sh
find "$T/1-small" -name 'vmimLatencyMeasurement-migrate-vms.json' -exec jq length {} +
find "$T/1-small" -path '*TR-VIRT-004*' -name jobSummary.json -exec jq -c \
  '.[] | select(.jobConfig.name == "migrate-vms")
   | {workloadFlags, qps: .jobConfig.qps, burst: .jobConfig.burst}' {} +
```

Expect `2` from the first command. The second must show `iterationVms` `"2"`,
`iterations` `"1"`, and `qps` and `burst` of `2`.

## Test 2: same scale with the stock thresholds

```sh
yq '.select.ids = ["TR-STOR-006"] | .overrides = {"TR-STOR-006": .overrides."TR-STOR-006"}' \
  "$T/small.yaml" > "$T/pvc.yaml"
live pvc 2-stock thresholds.json
verdicts "$T/2-stock"
```

Expected: both the SLA and `check:pvc-1000-bound` are `skip` with
`no threshold bar`. Before this PR the check was `pass` with only 10 PVCs.

## Test 3: changed evidence (replay, no cluster)

These replay the VM results from Test 1 with one thing changed. Run them all:

```sh
replay() { # name, TR, override, thresholds
  cat > "$T/$1.yaml" <<YAML
schema_version: "1"
name: pr292-$1
select: {ids: [$2]}
overrides:
  $2: {$3, results_dir: "$PWD/$T/$1-in"}
YAML
  bin/harness run --catalog catalog.json --thresholds "$4" --plan "$T/$1.yaml" \
    --workdir "$T/$1-work" --output "$T/$1" --skip-env --no-attestations > "$T/$1.log" 2>&1 || true
  echo "== $1"; verdicts "$T/$1"
}
copy() { # file, destination, TR
  mkdir -p "$T/$2-in"
  find "$T/1-small" -path "*$3*" -name "$1" -exec cp {} "$T/$2-in/" \;
}
edit() { jq "$2" "$1" > "$1.tmp" && mv "$1.tmp" "$1"; }

copy summary_boot_storm_results.json 3a TR-VIRT-001
replay 3a TR-VIRT-001 "num_vms: 100" thresholds.json

for name in 3b 3c; do
  copy summary_vm_creation_results.json "$name" TR-VIRT-018
  copy vm_creation_results.json "$name" TR-VIRT-018
done
edit "$T/3b-in/summary_vm_creation_results.json" '.successful = 2 | .failed = 1'
replay 3b TR-VIRT-018 "iteration_clones: 3" "$T/small-thresholds.json"

edit "$T/3c-in/vm_creation_results.json" '.[1] = .[0]'
replay 3c TR-VIRT-018 "iteration_clones: 3" "$T/small-thresholds.json"
```

| Case | Change | Expected |
| --- | --- | --- |
| 3a | 3-VM boot storm graded against a 100-VM plan | `error`: `num_vms: expected 100, observed 3`. **This is the original bug; it used to pass.** |
| 3b | One clone marked failed | `fail`: `run incomplete: 1 of 3 VMs failed` |
| 3c | One VM's sample replaced by a duplicate | `error`: `duplicate clone sample` |

## Test 4: node drain (disruptive)

This cordons and drains a worker. Choose one that runs nothing important and
has no VMs, and check that another worker can host three more VMs:

```sh
export TARGET=worker-1.example.com
oc get vmi -A -o wide | grep "$TARGET"    # must print nothing

cat > "$T/drain.yaml" <<YAML
schema_version: "1"
name: pr292-drain
select: {ids: [TR-VIRT-008]}
overrides:
  TR-VIRT-008: {target_node: "$TARGET", num_vms: 3, namespace_prefix: pr292-drain}
YAML
```

**4a. Another VM is on the node.** The harness must refuse before it creates or
drains anything:

```sh
oc create namespace pr292-other
oc apply -f - <<YAML
apiVersion: kubevirt.io/v1
kind: VirtualMachineInstance
metadata: {name: bystander, namespace: pr292-other}
spec:
  nodeSelector: {kubernetes.io/hostname: "$(oc get node "$TARGET" -o jsonpath='{.metadata.labels.kubernetes\.io/hostname}')"}
  domain:
    devices: {disks: [{name: root, disk: {bus: virtio}}]}
    resources: {requests: {memory: 128Mi}}
  volumes: [{name: root, containerDisk: {image: "quay.io/kubevirt/cirros-container-disk-demo:latest"}}]
YAML
oc wait vmi/bystander -n pr292-other --for=condition=Ready --timeout=5m

live drain 4a-occupied "$T/small-thresholds.json"
verdicts "$T/4a-occupied"
oc get node "$TARGET"                     # Ready, without SchedulingDisabled
oc get vmi bystander -n pr292-other       # still on the same node
oc delete namespace pr292-other
```

Expected: `error` naming `pr292-other/bystander`.

**4b. The node is free.** Repeat without the extra VM:

```sh
live drain 4b-free "$T/small-thresholds.json"
verdicts "$T/4b-free"
oc get node "$TARGET"                     # uncordoned again
```

Expected: `check:all-vms-evacuated` is `pass` with `(observed num_vms=3)`, and
`sla:evacuation_time` is graded. If the node lacks room, the run stops with
`N of 3 VMs are on target node`.

## Test 5: normal smoke run

```sh
make smoke-ci KUBECONFIG="$KUBECONFIG"
verdicts work/harness-smoke-report
```

`smoke-ci` reads `work/backends.local.yaml`, so define your backend there too.

Expected: no `error` verdicts. `check:pvc-1000-bound` and
`check:parallel-lifecycle-20` are now `pass` rather than `skip`, because the
smoke thresholds have bars for three PVCs and three VMs.

## Not covered live

A partly failed migration must report `fail`, not `error`. It is hard to cause
safely on a cluster, so a unit test covers it:

```sh
go test ./internal/tools/kubeburnerocp -run TestFailedMigrationReportsFail -v
```

## Clean up

```sh
oc get namespaces | grep -E 'pr292|virt-migration|virt-parallel|pvc-density'   # expect none
oc get nodes                                                                   # none cordoned
rm -rf work/pr292
```

If a test does not match, attach that run's `report.json` and `run.log` to the
PR after checking them for private data.
