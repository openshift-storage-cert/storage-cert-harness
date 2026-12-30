---
type: test-plan
title: TR-STOR-006 full-scale run
description: >-
  How to run TR-STOR-006 at its certification scope (1000 PVCs) — no dedicated
  plan ships; use the catalog defaults or a local plan file.
tags: [plan, TR-STOR-006, pvc-density]
timestamp: 2026-12-28T00:00:00Z
---

# TR-STOR-006 Full-Scale Run

**No `plans/tr-stor-006-*.yaml` ships any more.** Certification scope comes
from the catalog: `iterations: 1000` (required, default), `claim_size: 1Gi`
(default). The SLA bar (`pvc_bind_latency@p99 ≤ 30 s`) applies exactly at
that scope; the `pvc-1000-bound` check grades at any scale.

Local plan file (never commit site backends):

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

Run:

```bash
bin/harness preflight --catalog catalog.json \
  --plan tr-stor-006-full.yaml --backends backends.local.yaml
bin/harness run --catalog catalog.json --thresholds thresholds.json \
  --plan tr-stor-006-full.yaml --backends backends.local.yaml \
  --workdir ./out --output ./out -v
```

The run is certifiable only if both the 1000-scoped bar and the check pass.
See the [playbook](../playbooks/run-live-pvc-density.md) for backend setup.

## Related

- TR: [TR-STOR-006](../test-requirements/TR-STOR-006.md)
- Smaller run: [smoke](tr-stor-006-pvc-density-smoke.md)
- Failure paths: [negative testing](tr-stor-006-negative-plans.md)
