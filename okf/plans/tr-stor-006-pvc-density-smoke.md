---
type: test-plan
title: TR-STOR-006 smoke run
description: >-
  Wiring smoke for TR-STOR-006 at minimal scale — not certifiable: the SLA
  bar skips below 1000 iterations.
tags: [plan, TR-STOR-006, pvc-density, smoke]
timestamp: 2026-12-28T00:00:00Z
---

# TR-STOR-006 Smoke Run

Wiring smoke at minimal scale — **not certifiable**: the
`pvc_bind_latency@p99 ≤ 30 s` bar skips below 1000 iterations (the
`pvc-1000-bound` check still grades at smoke scale; a skipped bar alone
blocks certification).

**No `plans/tr-stor-006-*.yaml` ships any more, and
`make run-tr-stor-006` no longer works** (its plan file was removed); do not
use it. Smoke scale comes from a local plan override.

Local plan file (never commit site backends):

```yaml
schema_version: "1"
name: tr-stor-006-smoke
backend: <your-backend>
concurrency: 1
select:
  ids: [TR-STOR-006]
overrides:
  TR-STOR-006:
    workload: pvc-density
    iterations: 3
    claim_size: 256Mi
```

`claim_size: 256Mi` is optional — it only reduces load; the catalog default
is `1Gi`. (The shipped `harness-smoke-plan.yaml` uses the same smoke scale.)

Run:

```bash
bin/harness preflight --catalog catalog.json \
  --plan tr-stor-006-smoke.yaml --backends backends.local.yaml
bin/harness run --catalog catalog.json --thresholds thresholds.json \
  --plan tr-stor-006-smoke.yaml --backends backends.local.yaml \
  --workdir ./out --output ./out -v
```

A clean smoke run proves wiring only — the report will show the bar
skipped, so it is not certifiable. CI's smoke job grades against
`ci/config/smoke/thresholds-smoke.json`, which adds a smoke-scope bar
(`pvc_bind_latency ≤ 120 s` at `iterations: 3`); the local commands above
use the root `thresholds.json`. See the
[playbook](../playbooks/run-live-pvc-density.md) for backend setup.

## Related

- TR: [TR-STOR-006](../test-requirements/TR-STOR-006.md)
- Certification scale: [full-scale run](tr-stor-006-pvc-density.md)
- Failure paths: [negative testing](tr-stor-006-negative-plans.md)
