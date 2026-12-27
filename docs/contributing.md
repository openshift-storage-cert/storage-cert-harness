# Contributing

## Workflow

The project follows an ADR-driven, small-task SDLC (modeled on
osac-project/osac-workspace, adapted for a single Go repo):

1. **Decide** — significant design choices get an ADR in `decisions/` (copy
   `template.md`), reviewed and merged as a PR before large implementation.
2. **Slice** — break work into small tasks; a single stage adapter (e.g. one
   tool's `ResultParser`) is a good unit.
3. **Implement** — TDD where practical; parsers get golden-file tests.
4. **Review** — PR with review; branch protection on the default branch.

## Git

- Feature branches; open a PR into the default branch.
- AI-assisted commits carry an `Assisted-by:` trailer.
- Do not commit credentials or other sensitive artifacts. Public SLA thresholds
  may be committed under ADR-0017; backend credential handling is defined in
  ADR-0005.

## Local checks before pushing

See [ci.md](ci.md) for the full pipeline, versioning, and image contents.

```sh
pre-commit install          # yaml + md + go + secret-scan + version-lock
./ci/scripts/install-tools.sh
./ci/scripts/ci.sh
make set-next-version BINARY=1.0.0   # or IMAGE=1.0.0; see docs/ci.md Versioning
```

`make unittest` / `./ci/scripts/unittest.sh` are **unit tests only** (no cluster).
`make lint` and `make test` match the GitHub Actions lint and test jobs.

## Live cluster smoke before you open a PR

Shared-cluster CI smoke is triggered by
`storage-cert-harness-release-automation`. Contributors should use the local
smoke commands below before opening a PR.

### When you must run smoke locally

Run the full CI smoke plan on **your own dedicated OpenShift lab** (your
kubeconfig and `work/backends.local.yaml` — **not** the CI edge cluster) at
least **once** when your branch changes anything that would trigger CI live
smoke, for example:

- `cmd/**`, `internal/**`
- `catalog.json`, `thresholds.json`, `schemas/**`
- `Containerfile`, `ci/config/images.env`, or harness image / builder pins

Changes that touch **only** `go.mod`, `go.sum`, or `vendor/**` do **not** trigger
automatic CI smoke, but run smoke anyway if you changed behavior that depends on
those dependencies.

Design and path rules:
[`design/storage-cert-harness-ci-smoke-test.md`](design/storage-cert-harness-ci-smoke-test.md).

**Step-by-step local smoke** (prepare, validate, run, troubleshooting):
[`smoke-testing.md`](smoke-testing.md).

### How to run the smoke plan locally

See **[smoke-testing.md](smoke-testing.md)** for prerequisites, `make smoke-ci`,
staging, backend/kubeconfig overrides, script map, and troubleshooting.

Quick path after cluster setup ([cluster-setup-guide.md](cluster-setup-guide.md)):

```sh
make build
make image-build-local
cp /path/to/your/kubeconfig work/kubeconfig
make smoke-ci KUBECONFIG=work/kubeconfig
```

Optional: `BACKEND=<name>`, `KUBECTL_INSECURE_SKIP_TLS_VERIFY=true`. Reports:
`work/harness-smoke-report/`.

## Partner cluster setup

- [cluster-requirements.md](cluster-requirements.md) — hardware / OCP version / storage spec
- [cluster-setup-guide.md](cluster-setup-guide.md) — step-by-step setup guide and prerequisites checklist

## Adding a tool

See [adapter-authoring.md](adapter-authoring.md).

## Decision records

`decisions/NNNN-title.md` from `decisions/template.md`. Status lifecycle:
Proposed → Accepted → (Deprecated | Superseded by NNNN).
