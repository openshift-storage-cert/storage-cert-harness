# Korrel8r discovery for live plans

The harness provisions one [Korrel8r 0.12.3 Deployment](resources.yaml) per live kubeconfig path during shared setup. Repeated TRs reuse it. Offline plans skip this step. There is no plan URL or embedded engine.

The server listens on the Pod loopback interface. The harness selects a Pod behind the Service, opens a client-go port-forward, authenticates with a short-lived ServiceAccount token and checks that Korrel8r can read the generated namespace UID. It reconnects after Pod replacement. No Route or Ingress is required.

## Permissions and lifecycle

The harness needs permission to create and delete a generated namespace and the ClusterRole and ClusterRoleBinding in the manifest. It also needs to create a ConfigMap, ServiceAccount, Service and Deployment in the generated namespace, get the Service, list Pods, port-forward and request a ServiceAccount token. Kubernetes RBAC must allow granting the permissions in the manifest.

The server can get named objects of the listed kinds and create TokenReviews. It has no workload write permissions. The harness deletes its own RBAC and namespace with UID preconditions after all execution inventories close, including on partial setup failure. Workload teardown remains the tool’s responsibility.

## Discovery and gaps

The adapter reads sanitized source fields from the execution ledger and submits them as `start.objects` to the [REST API](https://korrel8r.github.io/korrel8r/docs/reference/rest/). The source can already be gone. A reverse reference without a UID requires a live source check. It checks the direct rule and validates returned identities. The ConfigMap supplies [the storage rules](rules.yaml). Korrel8r supplies `PVCToPV` and `PodToPVC`.

The REST graph omits queries with no matches. For deleted sources with a known PV, snapshot content or storage profile, the adapter checks the named target when the graph is empty. Failed checks become coverage gaps. The worker retries failed lookups and reports unresolved coverage gaps. A failed initial service setup prevents affected TRs from starting.

The Go adapter computes the CSI attachment name once per volume and node and passes it to the `PVToVolumeAttachment` rule as `attachmentName` on the submitted PV copy. If a required attachment has yet to appear, the tracker checks that same name. Both paths verify the PV, driver and node before accepting an attachment.

## Testing

Run `go test ./internal/inventory/...` for the offline HTTP fixtures. Set `KORREL8R_TEST_BINARY` to the absolute path of the matching Korrel8r executable to run the paired workload and discovery tests against a real loopback service backed by the fake Kubernetes API.

The live tests provision and remove their own service. Set `KORREL8R_TEST_KUBECONFIG`, `KORREL8R_TEST_NAMESPACE`, `KORREL8R_TEST_PVC` and `KORREL8R_TEST_UID` for an existing bound PVC. Add `KORREL8R_TEST_POD` and `KORREL8R_TEST_POD_UID` for a scheduled Pod with an attached CSI volume. Run `go test ./internal/inventory/korrel8r -run TestLive -v -count=1`.
