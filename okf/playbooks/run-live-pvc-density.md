---
type: playbook
title: Run TR-STOR-006 live pvc-density
description: Execute the full-scale pvc-density certification test against a real OpenShift cluster.
tags: [TR-STOR-006, live, openshift, pvc-density]
timestamp: 2026-12-28T00:00:00Z
---

# Run live pvc-density

## Trigger

Certify storage provisioning performance for TR-STOR-006 on a partner cluster.

## Prerequisites

- OpenShift cluster with a working storage class
- `kubectl` or `oc` on PATH with a valid kubeconfig
- Either the published harness image (it packages `kube-burner-ocp` via the
  harness-builder base — no host installs) or `kube-burner-ocp` on PATH for
  host-mode runs (`virtctl` is not needed for pvc-density)

## Steps

1. Copy `backends.example.yaml` to a gitignored `backends.local.yaml` and
   point it at your real storage class (keep credentials out of Git).
2. Write a local plan for the scope you want — full scale:

   ```yaml
   schema_version: "1"
   name: tr-stor-006-full
   backend: <your-backend>
   concurrency: 1
   select:
     ids: [TR-STOR-006]
   overrides:
     TR-STOR-006:
       workload: pvc-density
       iterations: 1000
       claim_size: 1Gi
   ```

   (smoke wiring check: `iterations: 3` — not certifiable)
3. `make build`
4. Preflight: `bin/harness preflight --catalog catalog.json --plan tr-stor-006-full.yaml --backends backends.local.yaml`
5. Run: `bin/harness run --catalog catalog.json --thresholds thresholds.json --plan tr-stor-006-full.yaml --backends backends.local.yaml --workdir ./out --output ./out -v`
6. Review `./out/report.json` / `report.md` / `report.junit.xml` /
   `report.junit.flat.xml` / `report.html`. Certifiable requires the
   1000-scoped bar (`pvc_bind_latency@p99 ≤ 30 s`) **and** a passing
   `pvc-1000-bound` check; check `status`, `health` and `certifiable` in the
   summary — a clean exit alone proves nothing.

## Scheduling

Adapter is **not parallel-safe**; exclusivity groups: `kube-burner`, `cdi`,
`storage`. Keep `concurrency: 1`.

## Troubleshooting

| Symptom | Likely cause |
|---------|--------------|
| `kube-burner-ocp` binary check fails in preflight | Host-mode run without the binary on PATH — use the published image or install it |
| `missing required param "claim_size"` / `"iterations"` | Plan override incomplete (catalog defaults usually cover these) |
| `workload "pvc-density" requires storage_class` | No backend selected — check `backend:` in the plan and `--backends` |
| No `jobSummary.json` collected | Workload failed before export — check `run.log` and the run subdirectory under the workdir |
| Run exits 0 but report says not certifiable | Bars skipped: the run was below the `iterations: 1000` scope — that is expected for smoke scales |

## Related

- [TR-STOR-006](../test-requirements/TR-STOR-006.md)
- [kube-burner-ocp adapter](../adapters/kube-burner-ocp.md)
- [Plan pages](../plans/tr-stor-006-pvc-density.md)
