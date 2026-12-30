# 0025. Run lifecycle: composition, checkpointing, and recovery

- **Status:** Accepted
- **Date:** 2026-12-28

## Context

[ADR-0014](0014-report-model-environment-attestations-and-exporters.md)
defined the report's content and
[ADR-0015](0015-scenario-runs-continue-from-merge-and-interactive-attestations.md)
its merge semantics, but neither described the run's lifecycle. Certification
runs are long, get interrupted, and resume; a report must say what state the
run is in, which invocations contributed, and whether the suite is
certifiable.

## Decision

- **Lifecycle state:** `status` (running | complete | partial | failed |
  abandoned) records run completion; `health` (healthy | degraded |
  unhealthy) records execution cleanliness independently of verdict
  outcomes; `certifiable` records eligibility and is false when any verdict
  is fail, error, or skip (any skip blocks certification, per
  [ADR-0022](0022-granular-preflight-failure-blocking.md)), when a
  certification-blocking incident exists, or when the run is not complete.
  They answer different questions and are reported separately.
- **Composition:** a report records the parts that produced it
  (`composition.parts[]`, kind initial | resume | recovery | retry), each
  with its own status, timestamps and run metadata (harness version, tool
  versions, backend). A resumed run adds a part rather than erasing history.
  Only `initial` and `resume` parts are produced today; a failing run
  finalizes as `partial` (`failed` is currently never assigned), and
  `harness recover` records an incident without appending a `recovery` part.
- **Checkpointing:** the CLI writes a checkpoint report to the output
  directory at run start and merges every orchestrator snapshot into it
  (`cmd/harness/checkpoint.go`), so an interrupted process leaves a
  `running` report containing the evidence gathered so far.
- **Recovery:** `harness recover` finalizes a stale `running` report as
  `abandoned`, recording an incident; it refuses reports in any other
  status. `harness simulate-report` writes deterministic example bundles
  (clean-composed, complete-with-incident, running-checkpoint,
  stalled-partial, abandoned-recovered) for CI and report-consumer
  development; it never contacts a cluster.
- **Executions and incidents:** each selected TR/variant records its own
  state machine (queued | running | completed | aborted), outcome, stage
  timings and artifact references. Abnormal conditions are recorded as
  incidents with severity and resolution state, deduplicated by id.
- **Continue-from composes with checkpointing:** the prior report is the
  base part and completed executions are not rerun (ADR-0015); execution
  identity is the structured `(TR, variant, scenario)` key
  ([ADR-0019](0019-shared-execution-identity.md)).

## Decision notes

### Options considered

- **Checkpoint + composed parts (chosen):** resumable, auditable history at
  the cost of more report surface to maintain.
- **Single-shot reports only:** simpler, but loses interrupted-run evidence
  and makes resume (ADR-0015) fragile.

### Consequences

Both JUnit reports (grouped and the flat Checkup profile, ADR-0020) render
from the composed model. Consumers must read `status`/`health`/`certifiable`
rather than infer success from process exit codes; a clean smoke run can exit
zero while `certifiable` is false.

Related: [ADR-0014](0014-report-model-environment-attestations-and-exporters.md),
[ADR-0015](0015-scenario-runs-continue-from-merge-and-interactive-attestations.md),
[ADR-0019](0019-shared-execution-identity.md),
[ADR-0020](0020-checkup-junit-profile.md),
[ADR-0022](0022-granular-preflight-failure-blocking.md).
