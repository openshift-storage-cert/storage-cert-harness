# Teardown feature tests

Run the four live scenarios on a development OpenShift cluster with the harness workload APIs installed. Select a CSI storage class that creates VolumeAttachments, binds immediately and reclaims volumes with the Delete policy. The Pod image must provide /bin/sh and sleep and support an arbitrary non-root UID.

```sh
export TRACKER_TEST_KUBECONFIG=/path/to/dev.kubeconfig
export TRACKER_TEST_STORAGE_CLASS=my-csi-class
export CHAOS_POD_IMAGE=my-registry/shell-image:tag
export TRACKER_TEST_OUTPUT="$PWD/out/teardown-e2e"
go test -tags=teardown_e2e -count=1 -timeout=30m -v ./tests/teardown
```

Each scenario starts a two-TR example plan against the real Kubernetes API. A separate client creates and removes resources in a unique namespace and verifies identities using Kubernetes UIDs. The four cases exercise Pod replacement while a PVC is mounted, replacement of a bound PVC, a finalizer holding a PV after namespace deletion, and a scoped watch that expires and must resume. The watch fault uses a loopback proxy for the tracker client.

The chosen output directory retains the harness log and the before-teardown and finish inventories for each execution. Omit TRACKER_TEST_OUTPUT for temporary artifacts.
