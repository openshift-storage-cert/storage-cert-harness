# Harness run guide

## Run a single plan with Make

From the repository root, choose the command for the plan you want to run.

| Plan | Command |
| --- | --- |
| Level 3 customer, load-80 | `make run-level3-customer-load-80` |
| Level 3 customer, no-load-80 | `make run-level3-customer-no-load-80` |
| Level 3 internal, minimal | `make run-level3-internal-minimal` |
| VM snapshot scale | `make run-tr-virt-010-vm-snapshot-scale` |
| VM snapshot smoke | `make run-tr-virt-010-vm-snapshot-smoke` |
| Virtbench FIO concurrent | `make run-virtbench-fio-concurrent` |
| Virtbench FIO live smoke | `make run-virtbench-fio-live-smoke` |

By default, each target runs its plan with Podman using the tools packaged in
`quay.io/virtarraycert/storage-cert-harness:main`. Runs skip manual attestations
and write verbose logs and reports to a new `out/<plan>/<run-id>/` directory
each time. `<plan>` comes from the selected plan's filename, including when
you set `PLAN`.

These targets use the repository's `thresholds.json` by default. For the full
harness smoke plan, follow the [live smoke workflow](../../../docs/smoke-testing.md).

Set `KUBECONFIG` to the file for your cluster and `BACKEND` to an entry in your
backend config. Make uses `backends.yaml` when present and falls back to
`ci/config/smoke/backends.local.yaml` for the bundled lab backends. Fill in any
cluster-specific values in the plan before running it.

Both run modes share the Kubernetes Lease used by CI smoke tests. Install `oc`
and `jq` on the host and use a kubeconfig with permission to manage the
`storage-cert-harness-smoke` Lease in `storage-cert-ci`. If another run holds
the Lease on that cluster, Make reports the holder and stops before launching
the harness.

Each plan or preflight attempt saves runner setup and Lease messages in its own
file under `logs/`. Harness runs write workload output to `run.log` in the run
directory.

```sh
export KUBECONFIG=/path/to/tlvbm-kubeconfig BACKEND=tlvbm
make run-tr-virt-010-vm-snapshot-smoke
```

Every target accepts these overrides as environment variables or Make arguments.

| Variable | Purpose |
| --- | --- |
| `HARNESS_IMAGE` | Use a custom container image |
| `PLAN` | Run a customized plan file |
| `CATALOG`, `THRESHOLDS`, `BACKENDS` | Use alternate input files |
| `RUN_DIR` | Use a specific report and work directory |
| `RUN_MODE=host` | Build `bin/harness` and use the tools on your `PATH` |

For different harness flags, use `bin/harness run` directly.

The Podman targets mount the kubeconfig and backend YAML as individual files.
If either config references a separate CA certificate, client certificate, key,
or backend credential file on the host, use `RUN_MODE=host` so the harness can
read those files.

For `run-level3-customer-no-load-80`, `FAR_CONFIG` defaults to
`./far-config.json` with the bundled plan. Podman mounts the manifest read-only
at `/far-config.json`, including when you set `PLAN`. Host mode uses `yq` v4 to
put the manifest's absolute path into a temporary copy of the bundled plan.
With a custom host plan, set `FAR_CONFIG` to override its `far_config` value or
leave it unset to use the plan's value. Set `FAR_CONFIG=` to skip the mount or
temporary plan override.

For the `make partner-*` workflow, see the
[partner certification guide](../../../PARTNER-CERTIFICATION-GUIDE.md).

### Build the image locally

```sh
make image-build-local
```

This rebuilds `bin/harness`, builds the image with Podman, and writes the local
image tag to `work/local-image-ref`. Set `HARNESS_IMAGE` to that tag to use the
local image for a plan target.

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

## Live cluster smoke

**Contributor guide:** [docs/smoke-testing.md](../../../docs/smoke-testing.md)
(prepare, validate, run, troubleshoot).

Live smoke runs the harness image against a real cluster using
`plans/harness-smoke-plan.yaml`. Configuration is **tracked** under
[`ci/config/smoke/`](../../config/smoke/README.md) and staged into gitignored
`work/` before a run.

### Prerequisites (your responsibility)

| Requirement | Notes |
| --- | --- |
| **Kubeconfig** | Place a readable file at `work/kubeconfig` (or pass another path via `KUBECONFIG=`). The repo does **not** ship cluster credentials. Your user must have RBAC to run the smoke plan and to create/update the coordination lease in `storage-cert-ci`. |
| **Podman** | Local image smoke uses Podman (`make image-build-local` writes `work/local-image-ref`). |
| **Cluster access** | Backend arrays in staged `work/backends.local.yaml` must match storage classes / snapshot classes available on the cluster. |
| **Tools** | `yq`, `kubectl` or `oc` (lease script), and a built harness image for local smoke. |

Tracked smoke config must not be edited casually — see
[ci/config/smoke/README.md](../../config/smoke/README.md).

### Quick start (first time or CI-style)

From the repo root:

```bash
make image-build-local
cp /path/to/your/kubeconfig work/kubeconfig
make smoke-ci
```

`smoke-ci` runs **clean → prepare → smoke**:

1. **`clean-smoke-env`** — harness work/report dirs, smoke run logs, staged config copies, stale `work/smoke-run.lock` (not `kubeconfig` or `local-image-ref`).
2. **`prepare-smoke-env`** — copies `ci/config/smoke/*` and repo `catalog.json` into `work/`.
3. **`run-harness-smoke`** — validates cluster/backend, acquires locks, runs the plan in Podman.

To prepare without cleaning (e.g. refresh config only):

```bash
make prepare-smoke-env
make run-harness-smoke
```

Override kubeconfig:

```bash
make run-harness-smoke KUBECONFIG=/path/to/kubeconfig
```

Published image smoke (Quay) uses `make run-quay-image-tests`; it still expects
`work/kubeconfig` and appropriate backends/thresholds staging for your pipeline.

### Concurrency: three layers

Smoke uses separate mechanisms so local runs do not stomp each other or shared lab clusters.

#### 1. Local smoke-run lock (`work/smoke-run.lock`)

- Acquired at the start of `run-image-tests.sh` via non-blocking `flock`.
- Only one harness smoke **script** run per repo checkout at a time.
- Exit code **3** if another run holds the lock (no long wait).

#### 2. Local image lock (`work/local-image.lock`)

- Held only from local image resolution through **Podman container start** (short window).
- Prevents two runs from racing on the same local image tag/tarball without blocking the full harness execution.

#### 3. Cluster coordination lease

- Resource: `storage-cert-ci/storage-cert-harness-smoke` (template in `ci/config/smoke/`).
- Acquired in `smoke-cluster-lease.sh` before the main harness work; released on exit.
- **Holder identity** (lease `spec.holderIdentity` and label `storage-cert-harness/ci-smoke`):
  - **GitHub Actions** live smoke: `GITHUB_RUN_ID`
  - **Override** (tests or custom CI): `HARNESS_SMOKE_LEASE_RUN_ID`
  - **Local:** `local-<user>-<epoch>-<pid>-<random>`
- **Lease annotations** (when set): `pr-number` from `LIVE_SMOKE_PR_NUMBER` or
  `GITHUB_PR_NUMBER`; `workflow-url` from GitHub Actions run metadata
  (`GITHUB_SERVER_URL`, `GITHUB_REPOSITORY`, `GITHUB_RUN_ID`); plus plan, git SHA,
  runner hostname, and API server host (see `docs/ci.md` cluster lease section).
- Exit code **2** if another CI job or operator holds the lease.
- Stale lease (crashed runner): delete with cluster admin tools, e.g.  
  `oc delete lease storage-cert-harness-smoke -n storage-cert-ci`

Logging: preflight output goes to `logs/run-image-tests-temp.log` until both the smoke-run lock and cluster lease succeed; then the log is archived and tee’d to `logs/run-image-tests.log`.

### Make targets

| Target | Description |
| --- | --- |
| `prepare-smoke-env` | Stage smoke bundle + `catalog.json` into `work/` |
| `clean-smoke-env` | Remove smoke artifacts, logs, staged configs |
| `smoke-env` | `clean-smoke-env` + `prepare-smoke-env` |
| `smoke-ci` | `smoke-env` + `run-harness-smoke` |
| `run-harness-smoke` | Live smoke with local Podman image |
| `run-quay-image-tests` | Smoke using published image (`VERSION=`) |
| `replay-smoke` | Offline example (no cluster) |

The root `Makefile` includes [`plans.mk`](plans.mk) for the plan shortcuts and
delegates the smoke targets to this directory’s `Makefile`.

### Scripts

| Script | Role |
| --- | --- |
| `run-plan.sh` | Run preflight or hold the cluster Lease while executing a plan |
| `prepare-smoke-env.sh` | Copy tracked smoke config into `work/` |
| `clean-smoke-env.sh` | Hygiene for repeat runs / CI |
| `run-image-tests.sh` | Local Podman smoke entry |
| `smoke-cluster-lease.sh` | Acquire/renew/release cluster lease |
| `live-cluster-smoke.sh` | CI wrapper around image smoke + lease |
| `run-quay-image-tests.sh` | Quay image path |
| `replay-smoke.sh` | Offline replay |

Self-test for lease logic: `ci/scripts/run-harness/test-smoke-cluster-lease.sh` (if present in your branch).
