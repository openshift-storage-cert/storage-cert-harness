# TR-STOR-002 VM I/O configuration evidence

## Answer for the configuration before this fix

At main commit `dd978e8435801c83537fbfd2bc6e0554554eb913`, the harness's default
FIO VMs did **not** request `ioThreadsPolicy` or
`ioThreads.supplementalPoolThreadCount`. No disk requested `dedicatedIOThread`
either. Under [KubeVirt's documented behavior](https://kubevirt.io/user-guide/storage/disks_and_volumes/#iothreads),
this disables dedicated disk IOThreads. FIO itself still uses asynchronous I/O
and parallel jobs; those are separate from QEMU IOThreads.

This establishes the source defaults, not the effective configuration of a
particular failed run. On December 10, 2026, both the active kubeconfig and the
workspace kubeconfig failed read-only VMI queries with an authentication error.
Live VM specifications, libvirt XML, and QEMU thread utilization could not be
verified in that initial investigation. A subsequent smoke attempt using a
working TLV kubeconfig verified the deployed VM specifications; see below.
A custom `fio_vm_template`, a different harness build, or cluster mutation
could change the deployed configuration.

The follow-up used the PR image built from `cc5c322f38f7` with builder 0.1.17
on OpenShift 4.22.24 / OpenShift Virtualization 4.22.18. The smoke plan selected
three FIO VMs for 50 seconds on `rhos-san-fc`; this was not the original
10-VM certification workload. All three live VMIs retained the requested
policy, count, and multiqueue settings. Their libvirt XML confirmed four domain
IOThreads and a scratch disk driver with `io='native'`, `cache='none'`,
`queues='4'`, and IOThread IDs 1 through 4. This verifies that the fix reaches
QEMU; it does not measure thread utilization or establish a latency improvement
against an otherwise identical untuned baseline.

A baseline smoke rerun supplied the exact pre-fix template from the main commit
above through `fio_vm_template`, while keeping the PR image and workload
settings unchanged. All three baseline VMIs still had 4 vCPUs and CPU request
4, but no IOThreads policy/count or multiqueue setting. Their libvirt XML had
no domain IOThreads or scratch disk thread mappings. Native I/O and cache mode
were already `native` and `none` on these block PVCs, so those effective modes
were the same in both configurations. Baseline and tuned VMI specifications,
libvirt XML, raw FIO output, and the measured comparison are retained as local
run artifacts, outside the tracked repository.

## Source trail

| Evidence | Source |
| --- | --- |
| Catalog defaults to 10 VMs and 4 KiB blocks. | [`catalog.json`](../catalog.json), TR-STOR-002 `params` |
| Customer load-80 plan sets `profile` and leaves the VM count at its catalog default. | [`plans/level3-customer-load-80.yaml`](../plans/level3-customer-load-80.yaml) |
| `num_vms` becomes inclusive `--start 1 --end N`; workload is `randrw`. | [`engine.go`](../internal/tools/virtbench/engine.go), `fioVMRange`, `fioArgs` |
| Harness defaults are runtime 600 seconds, `iodepth=64`, `numjobs=4`, size 10G; plan overrides are supported. | [`manifest.go`](../internal/tools/virtbench/manifest.go), `templateInputs`; [`engine.go`](../internal/tools/virtbench/engine.go), `defaultFIORuntime` |
| Before this fix: 2 guest vCPUs, 2 GiB RAM, CPU request 1, virtio disks, no IOThreads policy/count or block multiqueue. FIO uses `libaio` and `direct=1`. | [`fio-vm-template.yaml`](../internal/tools/virtbench/templates/TR-STOR-002/fio-vm-template.yaml), compare with the main commit above |
| Harness embeds the FIO template and renders it before handing `--vm-template` to Virtbench. A supplied template takes precedence. | [`templates.go`](../internal/tools/virtbench/templates.go), [`scenario.go`](../internal/tools/virtbench/scenario.go), [`manifest.go`](../internal/tools/virtbench/manifest.go), `prepareManifest` |
| The fleet result is the **worst per-VM p99 completion latency**, read from `clat_ns` and converted to milliseconds. | [`parse.go`](../internal/tools/virtbench/parse.go), `ParseFIO`, `parseCollectedFIO` |

The local Virtbench checkout at `~/.local/opt/virtbench` identifies itself as
2.0.0 in `setup.py`. Its `examples/vm-templates/fio-vm-template.yaml` also omits
IOThreads and multiqueue. Its
`io-benchmark/fio/measure-fio-performance.py:prepare_vm_yaml` substitutes
placeholders and does not inject these fields. This corroborates the omission;
it does not establish the Virtbench version used by the failed run. Packaged
tools come from the builder digest in [`ci/config/images.env`](../ci/config/images.env).

The 10-VM/default-FIO description is plan-specific. For example,
[`virtbench-fio-concurrent.yaml`](../plans/virtbench-fio-concurrent.yaml) requests
40 VMs with `iodepth=1` and `numjobs=1`, and
[`virtbench-fio-live-smoke.yaml`](../plans/virtbench-fio-live-smoke.yaml) requests
one VM with the same reduced queue/job settings. Neither describes the default
customer 10-VM workload.

## Fix and its limits

The embedded FIO VM now requests:

```yaml
spec:
  template:
    spec:
      domain:
        ioThreadsPolicy: supplementalPool
        ioThreads:
          supplementalPoolThreadCount: 4
        devices:
          blockMultiQueue: true
```

The measured `scratchdisk` also explicitly uses `bus: virtio`, `io: native`,
and `cache: none`. [Red Hat's feature documentation](https://developers.redhat.com/blog/2025/06/23/feature-introduction-multiple-iothreads-openshift-virtualization)
identifies virtio, multiqueue, and native I/O as requirements for disk queue
mapping to the supplemental pool. Native I/O requires storage that supports
direct I/O. Use a cluster version supporting supplemental pools (introduced in
OpenShift Virtualization 4.19).

Four threads are a starting configuration, not evidence that VM overhead has
been eliminated. The embedded template specifies 2 vCPUs and a CPU request of
1, but the packaged Virtbench rewrites these before deployment: the December 10
TLV smoke attempt deployed all three VMs with **4 vCPUs and a CPU request of
4**. Each VM also retained `supplementalPool`, a count of 4, and block multiqueue.
The packaged FIO runner identifies itself as Virtbench 2.0.0, but differs from
the older local checkout: `DEFAULT_VM_CPUS = 4` and `prepare_deployment` calls
`set_vm_cpus` even when `--vm-cpus` is absent. Thus the embedded YAML and the
version string alone do not establish effective VM CPU sizing.

These threads are not pinned or backed by reserved dedicated CPUs. The explicit
CPU request prevents automatic CPU request sizing for the pool. Host CPU
contention and guest scheduling can still affect latency. Custom
`fio_vm_template` files retain their own settings and must include equivalent
tuning when desired. Existing VMs need to be recreated by a run using the fixed
harness to pick up the new embedded template.

## Evidence needed from a rerun

Keep the failed run's VM count, FIO queue depth/jobs/runtime, storage backend,
thresholds, and background array load constant. Compare against the fixed
template; changing to the one-VM or shallow-queue plans would change the workload.
The `load-80` parameter is accepted as a profile label by `fioProfile`; it does
not itself generate or verify an 80% background array load.

For each test VMI, capture `spec.domain.ioThreadsPolicy`,
`spec.domain.ioThreads`, `spec.domain.devices`, and CPU resources. From its
virt-launcher pod, inspect `virsh dumpxml 1`: the scratch disk's driver should
show native I/O, queues, and IOThread mappings. Also capture host QEMU thread
utilization and guest CPU saturation during FIO, plus the raw per-VM FIO JSON.
Red Hat's feature documentation gives examples of libvirt XML and `pidstat`
inspection.

Until a controlled comparison is available, the missing IOThreads configuration
is a VM-side confounder. It does not establish the cause of the p99 failure or
whether the SLA is reasonable.
