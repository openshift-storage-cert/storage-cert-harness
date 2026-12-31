# Live watch stress test

Run from the repository root against a test cluster with kube-burner-ocp
available on PATH. Build the current harness so the test exercises the tracker
from the working tree.

```sh
go build -o bin/harness ./cmd/harness
go run ./tests/teardown/watchstress \
  -kubeconfig /path/to/kubeconfig \
  -storage-class my-immediate-delete-class \
  -noise-qps 200 \
  -output out/watch-stress-01
```

The custom plan runs TR-STOR-006 with 1,000 PVCs and 1,000 Pods. It uses 256 MiB
claims and an eight-minute kube-burner timeout. After the tool pipeline finishes,
the harness has 30 minutes to verify cleanup. The driver caps the entire run at
50 minutes. Allow capacity for 1,000 workload Pods plus the cluster's existing
workloads if the TR itself must pass. The inventory assessment is independent
of the TR verdict.

The background namespace produces ConfigMap, Pod, and PVC updates throughout
the harness run and cleanup. Its Pods have scheduling gates and its claims
request no provisioner. The driver verifies that the fixed `pvc-density`
namespace is absent before starting and removes its own noise namespace by UID
afterward. If kube-burner fails and leaves its namespace active, the driver
matches its execution label to a run artifact and requests deletion by UID
while the harness is still observing cleanup.

Inventory acceptance requires a clean cleanup result, 1,000 distinct workload
PVCs and Pods in the sampled ledger, zero noise namespace objects in the ledger,
and a mutation rate of at least half the requested QPS over at least 30 seconds.
The output directory contains the plan, run log, report, background traffic statistics, and ledger samples.
