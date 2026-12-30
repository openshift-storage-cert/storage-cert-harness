# 0024. Tool execution: host binaries packaged by harness-builder

- **Status:** Accepted
- **Date:** 2026-12-28

## Context

[ADR-0003](0003-harness-architecture-ports-and-adapters.md) prescribed
launching released tool images as Kubernetes Jobs/Pods, and
[ADR-0007](0007-virtbench-local-exec-and-replay.md) recorded local execution
as a virtbench-only exception. Today all three production integrations —
kube-burner, kube-burner-ocp and virtbench — execute host binaries from
`PATH`, and partner certification runs use the published harness image, whose
tool payload is owned by the digest-pinned `harness-builder` base
([ADR-0021](0021-builder-runtime-tool-dependency-boundary.md)). No
production integration sets `Image` (only the `example` reference tool does).

## Decision

- Tools execute as host binaries from `PATH` via `exec.CommandContext`. The
  `ToolIntegration.Image` field stays empty and is informational only.
- The harness image's runtime stage inherits the packaged tool payload
  (kube-burner, kube-burner-ocp, virtctl, virtbench, OpenShift/KubeVirt
  CLIs) and their runtime utilities (`jq`, `openssh-clients`) from the pinned
  `BUILD_IMAGE`; the harness does not install tool dependencies itself
  (ADR-0021).
- Host-mode runs require the same binaries on the host; preflight checks
  binary availability per workload (e.g. `virtctl` for virt-migration and
  virt-parallel).
- In-cluster Job execution remains a possible future refinement; nothing in
  the core depends on it. `internal/kube` stays a stub until then.

This refines the execution detail of ADR-0003 and the exception framing of
ADR-0007; ports-and-adapters, stage contracts and scheduling are unchanged.

## Decision notes

### Options considered

- **Host binaries from the packaged image (chosen):** one image to scan,
  ship and reproduce; nested per-tool Jobs would add RBAC and registry
  dependencies partner clusters may not allow.
- **Tool images as Jobs/Pods (ADR-0003 original):** implemented by no
  adapter; kept as a future option.
- **Vendored/rebuilt tools:** rejected by ADR-0001/0003, unchanged.

### Consequences

Interface documentation must not advertise image-Job execution as the norm
(see the `internal/stages` comment updates). Tool version evidence comes from
the builder's OCI labels — `RunMetadata.ToolVersions` is modelled but not
yet populated by any production path — not from image references. A future
move to Job-based execution needs a new record superseding this one.

Related: [ADR-0001](0001-language-go.md),
[ADR-0003](0003-harness-architecture-ports-and-adapters.md),
[ADR-0007](0007-virtbench-local-exec-and-replay.md),
[ADR-0021](0021-builder-runtime-tool-dependency-boundary.md).
