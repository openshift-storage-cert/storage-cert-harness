# TR-STOR-002 IOThreads

The FIO scratch disk defaults to block storage when the backend omits `storage_type` or no backend is selected. It uses native I/O and a pool of four IOThreads.

For NFS or other file storage, set `storage_type: file` alongside `storage_class` in the selected backend. The scratch disk uses one dedicated IOThread with threaded I/O and lets KubeVirt choose the cache mode.

## CPU configuration

The FIO VM template is the single source of truth for guest CPU sizing. The
harness derives virtbench's `--vm-cpus` (sockets × cores × threads) and
`--vm-cpu-request` (from `resources.requests.cpu`) from the rendered template,
so deployed FIO VMs keep the configured size instead of virtbench's default
of 4 vCPUs / request 4 (ECOPROJECT-5701). This applies to the default template
and to custom `fio_vm_template` values, in both Block and Filesystem volume
modes. A template that declares no CPU sizing falls back to virtbench's
default and logs a warning; a template that uses `spec.instancetype` keeps the
instancetype's size.
