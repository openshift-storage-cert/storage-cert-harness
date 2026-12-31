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

```sh
make run-tr-virt-010-vm-snapshot-smoke KUBECONFIG=/path/to/tlvbm-kubeconfig BACKEND=tlvbm
```

For all plan targets, execution modes, and preflight options, see the
[runner guide](ci/scripts/run-harness/README.md#run-a-single-plan-with-make).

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
  --log-level debug
```

The output directory contains `report.junit.xml`, `report.junit.flat.xml`, `report.json`, `report.md`, `report.html`,
and `run.log`. `report.html` is updated during the run and when it finishes. It shows one row
per TR execution, with outcome details and explicitly supplied plan/variant
parameters; catalog defaults are omitted. Failed checks and tool results are
distinguished from SLA failures in the row details. The harness writes
structured text logs to stderr and mirrors those records to `run.log`.
Adapter records use `logger=harness.run.<tool>.<stage>` for the stages
`preflight`, `provision`, `run`, `collect`, `parse`, and `teardown`.
Records include the emitting source location and carry the run ID, TR, and
variant where applicable. Tool stdout and stderr lines are logged at INFO, with
the original text in a `tool_output` field and a `stream` label. The harness
filters these records at WARN and ERROR, even when the tool text reports an error. Lines longer than
1,014 bytes include `tool_output_omitted_bytes` to mark how much was truncated.
The default INFO level shows run and test milestones, outcomes, and artifact
locations. A test that completes and misses a criterion reports `outcome=fail`
at INFO. Warnings flag degraded conditions where work can continue, and errors
identify operations that could not complete.

Use `--log-level error|warn|info|debug` with `run` or `preflight` to set the minimum level.
The selected level is also passed to kube-burner, kube-burner-ocp, and virtbench.
For Virtbench commands whose scripts reject WARN, the tool receives INFO and the
harness filters INFO records from the output.
DEBUG adds stage activity, queued tests, and tool diagnostics. The example above
saves those records in `./out/certification-run/run.log` and shows them on stderr.
`--verbose` (or `-v`) still selects DEBUG when `--log-level` is omitted.
An invalid `--log-level` emits a warning and falls back to INFO.

Submit `report.junit.xml` and
`report.json` together. The JUnit file carries the clean/degraded/incomplete
summary and points to the JSON file for incident details. Include `run.log` and the work directory's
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

Shared-cluster CI smoke is triggered by
`storage-cert-harness-release-automation`. This repository keeps the local smoke
entrypoints below for developer validation on a cluster you control.

On a fresh checkout, run `make image-build-local` first. It builds the harness
image and writes `work/local-image-ref`, which `make run-harness-smoke` requires.

```sh
make image-build-local
make prepare-smoke-env
make run-harness-smoke KUBECONFIG=/path/to/kubeconfig
```

`make run-harness-smoke` uses `plans/harness-smoke-plan.yaml` with the staged
smoke thresholds and takes a cluster lease to prevent overlapping runs. Staged
backends come from `ci/config/smoke/` unless you keep a gitignored
`work/backends.local.yaml`. Set `BACKEND=` to match your backend name.
For setup and troubleshooting, see the [smoke-testing guide](docs/smoke-testing.md).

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
