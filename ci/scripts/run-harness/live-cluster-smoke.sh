#!/usr/bin/env bash
# Run the trusted harness image against the PR smoke plan on the live cluster.
set -euo pipefail

_run_harness_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../ci-utils.sh
source "${_run_harness_dir}/../ci-utils.sh"
# shellcheck source=smoke-cluster-lease.sh
source "${_run_harness_dir}/smoke-cluster-lease.sh"

ci_log_init "live-cluster-smoke"
smoke_execution_start_epoch="$(date +%s)"
smoke_kubeconfig_tmp=""

print_smoke_execution_time() {
	local elapsed=$(( $(date +%s) - smoke_execution_start_epoch ))
	echo "Total execution time: ${elapsed}s"
}

cleanup_live_smoke_inputs() {
	[[ -z "${smoke_kubeconfig_tmp}" ]] || rm -f -- "${smoke_kubeconfig_tmp}"
}

: "${LIVE_SMOKE_SRC_DIR:?LIVE_SMOKE_SRC_DIR must point at the extracted PR artifact}"
: "${LIVE_SMOKE_HEAD_SHA:?LIVE_SMOKE_HEAD_SHA is required}"
: "${LIVE_SMOKE_PR_NUMBER:?LIVE_SMOKE_PR_NUMBER is required}"

src_root="$(cd "${LIVE_SMOKE_SRC_DIR}" && pwd)"
[[ -f "${src_root}/plans/harness-smoke-plan.yaml" ]] || die "PR source missing plans/harness-smoke-plan.yaml"
echo "live-cluster-smoke: pr=${LIVE_SMOKE_PR_NUMBER} head_sha=${LIVE_SMOKE_HEAD_SHA}"
echo "trusted_runner_root=${REPO_ROOT} pr_source=${src_root}"

require_cmd podman
require_cmd yq
require_cmd jq

kubeconfig="${LIVE_SMOKE_KUBECONFIG:-${KUBECONFIG:-}}"
if [[ -z "${kubeconfig}" && -n "${CI_CLUSTER_KUBECONFIG:-}" ]]; then
	smoke_kubeconfig_tmp="$(mktemp)"
	chmod 0600 "${smoke_kubeconfig_tmp}"
	printf '%s' "${CI_CLUSTER_KUBECONFIG}" | base64 -d >"${smoke_kubeconfig_tmp}"
	kubeconfig="${smoke_kubeconfig_tmp}"
fi
[[ -s "${kubeconfig}" && -r "${kubeconfig}" ]] || die "kubeconfig is missing or unreadable"
export KUBECONFIG="${kubeconfig}"
export SMOKE_CLUSTER_LEASE_KUBECONFIG="${kubeconfig}"

stage_smoke_work_config
if [[ -n "${HARNESS_BACKENDS_YAML:-}" ]]; then
	printf '%s\n' "${HARNESS_BACKENDS_YAML}" >"${REPO_ROOT}/work/backends.local.yaml"
	chmod 0600 "${REPO_ROOT}/work/backends.local.yaml"
fi
[[ -s "${REPO_ROOT}/work/backends.local.yaml" ]] || die "live smoke backend configuration is missing"

plan_file="${src_root}/plans/harness-smoke-plan.yaml"
backend="${BACKEND:-$(yq e -r '.backend // ""' "${plan_file}")}"
[[ -n "${backend}" ]] || die "live smoke plan has no backend"
export YQ_BACKEND="${backend}"
backend_name="$(yq e -r '.backends[] | select(.name == strenv(YQ_BACKEND)) | .name' "${REPO_ROOT}/work/backends.local.yaml")"
[[ "${backend_name}" == "${backend}" ]] || die "backend '${backend}' is not defined"

oc_args=(--kubeconfig "${kubeconfig}")
[[ "${KUBECTL_INSECURE_SKIP_TLS_VERIFY:-false}" != true ]] || oc_args+=(--insecure-skip-tls-verify=true)
oc "${oc_args[@]}" whoami --show-server >/dev/null || die "cluster is not reachable"

smoke_cluster_lease_acquire "harness-smoke" "${plan_file}"
smoke_cluster_lease_install_traps "print_smoke_execution_time; cleanup_live_smoke_inputs; _ci_log_flush"
smoke_cluster_lease_start_renewal_loop

mkdir -p "${REPO_ROOT}/work/harness-smoke-work" "${REPO_ROOT}/work/harness-smoke-report"
image="${LIVE_SMOKE_IMAGE:-${HARNESS_IMAGE:-${QUAY_IMAGE:-quay.io/virtarraycert/storage-cert-harness}:main}}"
image_tar="${LIVE_SMOKE_IMAGE_TAR:-${IMAGE_TAR:-${REPO_ROOT}/dist/harness-image.tar}}"
if [[ -s "${image_tar}" ]]; then
	echo "live smoke: loading harness image from ${image_tar}"
	load_output="$(podman load -i "${image_tar}")"
	echo "${load_output}"
	image="$(printf '%s\n' "${load_output}" | sed -n 's/^Loaded image[s]*: //p' | tail -1)"
	[[ -n "${image}" ]] || die "could not determine image loaded from ${image_tar}"
else
	echo "live smoke: using harness image ${image}"
fi

podman_args=(
	run --rm --pids-limit=8192 --userns=keep-id --user "$(id -u):$(id -g)" --network=host
	-v "${REPO_ROOT}/work:/work:Z"
	-v "${src_root}/plans:/plans:ro,Z"
	-v "$(realpath "${kubeconfig}"):/work/kubeconfig:ro,Z"
	-w /work
	-e KUBECONFIG=/work/kubeconfig
	-e KUBECTL_INSECURE_SKIP_TLS_VERIFY="${KUBECTL_INSECURE_SKIP_TLS_VERIFY:-false}"
)
harness_args=(
	--catalog /work/catalog.json
	--thresholds /work/harness-run-thresholds.json
	--plan /plans/harness-smoke-plan.yaml
	--backends /work/backends.local.yaml
	--backend "${backend}"
	--workdir /work/harness-smoke-work
	--output /work/harness-smoke-report
	--no-attestations
	--verbose
)
podman "${podman_args[@]}" "${image}" run "${harness_args[@]}"

report="${REPO_ROOT}/work/harness-smoke-report/report.json"
[[ -s "${report}" ]] || die "live smoke did not produce ${report}"
jq -e '(.health == "healthy") and ([.executions[]?.outcome // empty] | all(. != "fail" and . != "error")) and ([.verdicts[]?.outcome // empty] | all(. != "fail"))' "${report}" >/dev/null ||
	die "live smoke report failed health, execution, or verdict gate"
echo "live smoke: report passed health and outcome gates"
