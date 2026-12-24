# storage-cert-harness

Storage certification test harness for OpenShift / OpenShift Virtualization. It
orchestrates upstream test tools, grades their results against SLA gates, and
emits a certification report.

## Partner and customer certification

If you are certifying storage on your cluster, start here:

**[PARTNER-CERTIFICATION-GUIDE.md](PARTNER-CERTIFICATION-GUIDE.md)**

That guide runs the published image
[`quay.io/virtarraycert/storage-cert-harness:main`](https://quay.io/repository/virtarraycert/storage-cert-harness?tab=tags)
with Podman (no local build). Quick commands after preparing `backends.yaml` and
`KUBECONFIG`:

```sh
export BACKEND=partner-storage KUBECONFIG=/path/to/kubeconfig
make partner-preflight
make partner-cert-load-80
make partner-cert-no-load-80
make partner-package-results   # Level 3 bundle after load-80 + no-load-80 runs
```

Level 3 uses `plans/level3-customer-load-80.yaml`,
`plans/level3-customer-no-load-80.yaml`, and root `thresholds.json` for both runs.
Set `BACKEND` to match your `backends.yaml` entry; customize plan placeholders
(nodes, snapshots) per the guide **§3**. Each `make partner-*` run also writes
a transcript under `logs/` in the repo; see the guide for `run.log` paths when
reporting errors.

Host tools for `make partner-*` (install once, then `make` as usual):

> **Notice:** The installer may install missing `make`, `tar`, `curl`, or
> Podman through the system package manager. On Linux this can use `sudo` and
> make system-wide package changes; on macOS it can modify Homebrew packages.
> Use the manual installation instructions in
> [PARTNER-CERTIFICATION-GUIDE.md](PARTNER-CERTIFICATION-GUIDE.md) if you want
> more control.

```sh
./ci/scripts/install-partner-tools.sh          # installs missing tools, then verifies each binary
./ci/scripts/install-partner-tools.sh --check  # same verification without installing
```

See **Verify prerequisites** in [PARTNER-CERTIFICATION-GUIDE.md](PARTNER-CERTIFICATION-GUIDE.md) for manual copy-paste checks.

`install-partner-tools` is **not** a Make target. It makes a best-effort attempt
to install missing **make**, **tar**, **curl** (when needed), and **podman**
using **dnf** or **apt** on Linux, or **brew** on macOS. On macOS, Homebrew
installs GNU Make as `gmake`; the script makes it available as `make` under
`~/.local/bin`. **yq** is downloaded from GitHub into **`~/.local/bin`** for
your user, not `/usr/bin`. New terminals do not pick that up until you run
`source ./ci/scripts/partner-host-env.sh` (or put `~/.local/bin` on `PATH`).
`jq` is not required on a partner certification host: it is packaged in the
harness image for kube-burner-ocp hooks and used by developer smoke/image
tests. **git** must be installed before cloning; **oc** must be installed from
Red Hat. See
[PARTNER-CERTIFICATION-GUIDE.md](PARTNER-CERTIFICATION-GUIDE.md) Prerequisites.

---

## Developers and contributors

> **Status:** early scaffold. The architecture and contracts are in place with a
> working reference tool (`example`) that runs offline. Real tool integrations
> and a live-cluster runner are in progress.

### Prerequisites

- GNU Make
- Go 1.27 or newer
- `jq` for developer smoke/image tests and CI lease helpers
- `virtbench` only when running `bin/harness` directly outside the container

Container-based runs use the virtbench binary packaged in the harness image;
the developer installer does not install virtbench on the host. Direct host
runs must install virtbench separately and place it on `PATH`.

Verify the required tools:

```sh
make --version
go version
```

### Quickstart

```sh
make build
./bin/harness list --catalog examples/catalog.example.json
./bin/harness run  --catalog examples/catalog.example.json \
                   --thresholds thresholds.example.json \
                   --partner-level 3 --output ./out
```

`thresholds.example.json` contains example values. The certification
`thresholds.json` is supplied with the repository inputs and is passed at run
time via `--thresholds <path>` or `HARNESS_THRESHOLDS`.

### Run a single plan with Make

Choose the command for the plan you want to run.

| Plan | Command |
| --- | --- |
| Level 3 customer, load-80 | `make run-level3-customer-load-80` |
| Level 3 customer, no-load-80 | `make run-level3-customer-no-load-80` |
| Level 3 internal, minimal | `make run-level3-internal-minimal` |
| VM snapshot scale | `make run-tr-virt-010-vm-snapshot-scale` |
| VM snapshot smoke | `make run-tr-virt-010-vm-snapshot-smoke` |
| Virtbench FIO concurrent | `make run-virtbench-fio-concurrent` |
| Virtbench FIO live smoke | `make run-virtbench-fio-live-smoke` |

Each target runs its plan with Podman using the tools packaged in
`quay.io/virtarraycert/storage-cert-harness:main`. Runs skip manual attestations
and write verbose logs and reports to `out/<plan>/` by default.

These targets use the repository's `thresholds.json` by default. For the full
harness smoke plan, follow the [live smoke workflow](docs/smoke-testing.md).

Set `KUBECONFIG` to the file for your cluster and `BACKEND` to an entry in your
backend config. Make uses `backends.yaml` when present and falls back to
`ci/config/smoke/backends.local.yaml` for the bundled lab backends. Fill in any
cluster-specific values in the plan before running it.

```sh
export KUBECONFIG=/path/to/tlvbm-kubeconfig BACKEND=tlvbm
make run-virtbench-fio-live-smoke
```

Every target accepts these overrides as environment variables or Make arguments.

| Variable | Purpose |
| --- | --- |
| `HARNESS_IMAGE` | Use a custom container image |
| `PLAN` | Run a customized plan file |
| `CATALOG`, `THRESHOLDS`, `BACKENDS` | Use alternate input files |
| `RUN_DIR` | Set the report and work directory |
| `RUN_MODE=host` | Build `bin/harness` and use the tools on your `PATH` |

For different harness flags, use `bin/harness run` directly.

The Podman targets mount the kubeconfig and backend YAML as individual files.
If either config references a separate CA certificate, client certificate, key,
or backend credential file on the host, use `RUN_MODE=host` so the harness can
read those files.

For `run-level3-customer-no-load-80` in Podman, `FAR_CONFIG` defaults to
`./far-config.json`, including when you set `PLAN`. Make mounts the manifest
read-only at `/far-config.json`. Set `FAR_CONFIG` to use a different manifest or
set `FAR_CONFIG=` to omit the mount for a custom plan. In host mode, set
`far_config` in your plan to the manifest's host path.

For the partner certification workflow, use the `make partner-*` targets above.

### Build the image locally

```sh
make image-build-local
```

This rebuilds `bin/harness`, builds the image with Podman, and writes the local
image tag to `work/local-image-ref`.

### Preflight checks

`make preflight` checks the selected plan and backend before a full run. It
defaults to `plans/harness-smoke-plan.yaml` and accepts the same `PLAN`,
`CATALOG`, `BACKENDS`, `BACKEND`, `KUBECONFIG`, `HARNESS_IMAGE`, and `RUN_MODE`
overrides as the plan targets. Use the same inputs as your intended run.

```sh
make preflight KUBECONFIG=/path/to/kubeconfig BACKENDS=backends.yaml BACKEND=my-storage \
  PLAN=plans/virtbench-fio-live-smoke.yaml
```

Preflight prints one `[PASS]`, `[FAIL]`, `[WARN]`, or `[SKIP]` line per check,
then summarizes the results. Skipped checks include a reason, such as replay
mode or a missing CLI needed to query the cluster. Independent checks continue
after failures. Failed checks or invalid inputs make the command exit non-zero.

### Run artifacts

Pass the same writable directory to `--workdir` and `--output` when collecting
results for submission:

```sh
./bin/harness run \
  --catalog /path/to/catalog.json \
  --thresholds /path/to/thresholds.json \
  --backends /path/to/backends.yaml \
  --workdir ./out/certification-run \
  --output ./out/certification-run \
  --verbose
```

The output directory contains `report.junit.xml`, `report.junit.flat.xml`, `report.json`, `report.md`, `report.html`,
and `run.log`. `report.html` is updated during the run and when it finishes. It shows one row
per TR execution, with outcome details and explicitly supplied plan/variant
parameters; catalog defaults are omitted. Failed checks and tool results are
distinguished from SLA failures in the row details. `run.log` contains harness log messages and stdout/stderr from
the kube-burner and kube-burner-ocp subprocesses. virtbench output is included
through the harness logger. During a run, progress messages show completed and
remaining plan executions; add `--verbose` (or `-v`) to include running and
queued test lists. Submit `report.junit.xml` and `report.json` together;
the JUnit file carries the clean/degraded/incomplete summary and points to the
JSON file for incident details. Include `run.log` and the work directory's
tool-generated result artifacts as supporting evidence.

`report.junit.flat.xml` contains one suite of graded verdicts for consumers that
read only the first JUnit suite. Its [Checkup JUnit profile](docs/checkup-junit-profile.md)
defines the case identity, outcomes and compatibility rules. Use the grouped
report and JSON for complete environment and certification evidence.

The JUnit root properties include `harness.status`, `harness.health`,
`harness.certifiable`, `harness.incidents_present`,
`harness.composition.parts_count`, and `harness.report_json`.

Reports are checkpointed atomically while a run is active. If a process is
interrupted, the last `report.json` remains marked `running`, `partial`, or
`abandoned` instead of disappearing. Recover a stale checkpoint with:

```sh
./bin/harness recover --output ./out/certification-run
```

Use `--timeout 2h` (or another Go duration) to turn a run-wide deadline into a
recorded cancellation incident and a partial report.

The offline scenario generator exercises report consumers without a cluster:

```sh
./bin/harness simulate-report --output ./out/report-scenarios
```

### How it works

Ports-and-adapters. The KB export **v2.0 two-file contract** drives a run —
`catalog.json` (per-Test-Requirement metadata) and `thresholds.json` (SLA
thresholds and check definitions), joined on TR id and required to share the
same `kb_git_commit`. Each tool is an adapter bundle implementing small
stage interfaces (`Preflight → Provision → Run → Collect → Parse`); the core
scores each Test Requirement into one verdict per SLA and per check, then renders
a report. See [`docs/architecture.md`](docs/architecture.md),
[ADR-0003](decisions/0003-harness-architecture-ports-and-adapters.md), and
[ADR-0006](decisions/0006-adopt-kb-export-v2-contract.md).

### Adding a tool

Copy `internal/tools/example/` and follow
[`docs/adapter-authoring.md`](docs/adapter-authoring.md). Virtbench’s shared
`ssh-test-pod` uses a pinned `quay.io/virtarraycert/ssh-helper` digest;
see [`docs/ssh-helper-image.md`](docs/ssh-helper-image.md) to update it.

### Secret handling

`thresholds.json` is a repository input for certification runs. Backend
credentials remain references to files or Kubernetes Secrets; do not commit
plaintext backend credentials. Use `backends.example.yaml` as the template.

### Layout

See [`AGENTS.md`](AGENTS.md) for the directory map and contributor rules,
[`docs/ci.md`](docs/ci.md) for CI, and [`decisions/`](decisions/)
for architecture decision records.

### Release artifact

The harness **ships as a container image** ([ADR-0011](decisions/0011-harness-ships-as-container-image.md)):
`quay.io/virtarraycert/storage-cert-harness:<image_version>` (`:main` on the
default branch). The image includes `harness`, `kube-burner-ocp`, and `virtbench`
on `PATH`. `harness version` reports the **binary** version track;
the image tag uses the **image** version track. See [`docs/ci.md` Versioning](docs/ci.md#versioning).

`make build` still produces a local `bin/harness` for development. CI
build/scan/push: [`docs/ci.md`](docs/ci.md).

### CI

Lint, unit tests, secret-scan, supply-chain, offline replay-smoke, binary build
(linux/amd64 artifact), and container image build/scan (podman locally):
[`docs/ci.md`](docs/ci.md). One-time: `./ci/scripts/install-tools.sh`.

#### Live cluster smoke (contributor responsibility)

Shared-cluster CI smoke is defined in
[`docs/design/storage-cert-harness-ci-smoke-test.md`](docs/design/storage-cert-harness-ci-smoke-test.md)
and implemented by [`.github/workflows/ci-live-smoke.yml`](.github/workflows/ci-live-smoke.yml)
when the repository variable `CI_LIVE_SMOKE_ENABLED` is `true` and the `live-smoke`
environment is configured. Until then, run smoke **locally** (below).

When CI live smoke is enabled, smoke does **not** run automatically on PR open.
Request it with `/run-live-smoke`, **Actions → CI Live Smoke → Run workflow**
(`pr_number`), or rely on the **daily schedule** when an open PR had activity in
the last 24 hours. A **failed** run **blocks merge** until you investigate and
get a passing on-demand re-run. That does not replace validation on **your own**
cluster before you open the PR.

If your change touches paths that **trigger** CI live smoke (`cmd/`, `internal/`,
`catalog.json`, `Containerfile`, image/tool pins, etc. — **not** `vendor/` or
`go.mod` alone), you **must** run the smoke plan at least **once** on a
**dedicated lab cluster you control** (not the CI edge cluster) before you rely on
upstream CI:

Full guide: [`docs/smoke-testing.md`](docs/smoke-testing.md).

```sh
make image-build-local
make prepare-smoke-env
make run-harness-smoke KUBECONFIG=/path/to/kubeconfig
```

`make run-harness-smoke` uses `plans/harness-smoke-plan.yaml` with the staged
smoke thresholds and takes a cluster lease to prevent overlapping runs. Staged
backends come from `ci/config/smoke/` unless you keep a gitignored
`work/backends.local.yaml`.
Set `BACKEND=` to match your backend name. When CI live smoke is
enabled, see [`docs/contributing.md`](docs/contributing.md) for on-demand re-runs
(`/run-live-smoke`, GitHub Actions UI, or `gh pr comment`).

### Report metrics

Reports include measurements matching each test's catalog `sla` descriptors by
default, even when no threshold is set. A descriptor with a percentile includes
only that percentile; one without includes all measured percentiles of that name.
Tests without metric descriptors have no default measurements.

Add informational metrics for every selected test with
`--report-metric extra_metric,latency@p99` (the flag can be repeated).
To add metrics for individual tests, set them in the plan:

```yaml
report_metrics:
  TR-STOR-006:
    - podReady@p99
    - extra_metric
```

CLI and plan requests are additive. A bare metric name includes all its measured
percentiles; `name@percentile` selects one. Missing requested metrics produce
warnings in the logs and JSON, Markdown, and JUnit reports. They do not change
verdicts or the exit status. Selection only controls report measurements: grading
still receives every parsed metric, and required SLA failures retain their
existing behavior. Extras must already be produced by the tool; requesting a
metric does not enable additional collection.

### Named plan variants

A plan can run a selected TR with several parameter combinations:

```yaml
schema_version: "1"
name: pvc-density-variants
select:
  ids: [TR-STOR-006]
variants:
  TR-STOR-006:
    - name: small
      params:
        iterations: 10
    - name: large
      params:
        iterations: 100
```

The workload sizes above are illustrative. Parameter precedence is catalog
defaults → plan `overrides` → variant `params`. A variant list replaces that
TR's default execution; TRs without variants still run once. Names must be unique
within a TR and contain letters, digits, underscores or hyphens, starting with a
letter or digit. Empty lists and unknown catalog TR IDs are errors. Selection
filters still apply; variants do not select additional TRs.

Each variant runs the full pipeline with a fresh state bag and a separate artifact
directory under `variants/<hex-encoded-TR-ID>/<hex-encoded-variant-name>/`.
Variants of a tool run sequentially under its existing scheduling constraints;
shared run/group setup still runs once. Ordinary TRs retain their existing batch
execution. The grader matches `when` against each variant's resolved parameters.

JSON verdicts and measurements carry an optional `variant` field alongside the
original `tr` ID. Markdown and JUnit identify executions as `TR-ID [variant]`;
all variants contribute to certification grading. Keep the plan with the report
for parameter provenance: resolved parameter maps are not serialized, since tool
parameters may include sensitive configuration. Existing plans need no changes.

When using `--continue-from`, every completed execution for the matching
scenario is skipped, including completed failures. Running and queued
executions are run. Use `--retry-failed` when failed/error executions should be
rerun explicitly. Distinct variants and scenarios are retained, and a rerun of
the same TR, scenario, variant, and item replaces its earlier result while the
run-part history remains in the composed report.

## License

Apache-2.0 (see `LICENSE`).
