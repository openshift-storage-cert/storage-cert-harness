---
type: test-plan
title: TR-STOR-006 negative testing
description: >-
  How TR-STOR-006 failure paths manifest — the old negative plan YAMLs are
  gone; failure behavior is verified through preflight, backend errors and
  the parser's fail fixture.
tags: [plan, negative-test, TR-STOR-006]
timestamp: 2026-12-28T00:00:00Z
---

# Negative Testing (TR-STOR-006)

The shipped `tr-stor-006-pvc-density-negative*.yaml` plans were removed.
The three distinct failure paths today:

1. **Unknown backend name** — the run refuses to start (`backend %q not found
   in %s`) before any cluster call.
2. **Nonexistent storage class** — preflight's storage-class check (cached
   via `CheckOnce`) fails for the TRs that need it; kube-burner itself would
   time out waiting for PVCs to bind.
3. **Failed/timed-out job** — `jobSummary.json` rows carry
   `passed: false` + `executionErrors`, native grades fail, `jobs_passed`
   fails, and the report is not certifiable.

Parser behavior for path 3 is golden-tested with the fail fixture
(`internal/tools/kubeburnerocp/testdata/pvc-density-results/jobSummary-fail.json`):

```json
{
  "passed": false,
  "executionErrors": "timed out waiting for actions to be completed",
  "workloadFlags": { "storageClassName": "harness-nonexistent-sc" }
}
```

## Related

- [jobSummary schema](../output-schema/jobSummary.md)
- [TR-STOR-006](../test-requirements/TR-STOR-006.md)
