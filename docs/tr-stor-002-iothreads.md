# TR-STOR-002 IOThreads

The FIO scratch disk defaults to block storage when the backend omits `storage_type` or no backend is selected. It uses native I/O and a pool of four IOThreads.

For NFS or other file storage, set `storage_type: file` alongside `storage_class` in the selected backend. The scratch disk uses one dedicated IOThread with threaded I/O and lets KubeVirt choose the cache mode.
