#!/usr/bin/env bash
set -euo pipefail

run_harness_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../ci-utils.sh
source "${run_harness_dir}/../ci-utils.sh"

[[ $# -eq 2 ]] || die "usage: $0 {run|preflight} DEFAULT_PLAN"
operation="$1"
default_plan="$2"
selected_plan="${PLAN:-${default_plan}}"
plan="${selected_plan}"
plan_name="${default_plan##*/}"
plan_name="${plan_name%.yaml}"
run_mode="${RUN_MODE-container}"
catalog="${CATALOG-catalog.json}"
backends="${BACKENDS-ci/config/smoke/backends.local.yaml}"
far_config="${FAR_CONFIG-./far-config.json}"
staged_plan=""
if [[ ! -v BACKENDS && -f backends.yaml ]]; then
	backends=backends.yaml
fi

case "${operation}" in
run)
	thresholds="${THRESHOLDS-${HARNESS_THRESHOLDS:-thresholds.json}}"
	thresholds="${thresholds:-thresholds.json}"
	;;
preflight) ;;
*) die "expected run or preflight, got ${operation}" ;;
esac

cleanup_plan_runner() {
	if [[ -n "${staged_plan}" ]]; then
		rm -f -- "${staged_plan}"
	fi
	_ci_log_flush
	wait "${log_writer_pid}" || true
}

runner_log="$(mktemp -- "${LOG_DIR}/${operation}-${plan_name}.XXXXXX.log")"
exec {terminal_out}>&1 {terminal_err}>&2
_ci_log_start_tee "${runner_log}"
log_writer_pid=$!
trap cleanup_plan_runner EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
printf 'Runner log: %s\nPlan: %s (%s mode)\n' "${runner_log}" "${selected_plan}" "${run_mode}"

mount_input() {
	local path="$1" destination="$2" label="$3"
	[[ -f "${path}" && -r "${path}" ]] || die "expected a readable file for ${destination}: ${path}"
	launcher+=(-v "$(realpath -e -- "${path}"):${destination}:ro,${label}")
}

validate_far_config() {
	[[ -f "${far_config}" && -r "${far_config}" && -s "${far_config}" ]] ||
		die "set FAR_CONFIG to a readable nonempty FAR manifest: ${far_config}"
}

prepare_host_far_plan() {
	[[ "${operation}" == run && "${plan_name}" == level3-customer-no-load-80 && -n "${far_config}" ]] || return 0
	[[ -v FAR_CONFIG || "${selected_plan}" -ef "${default_plan}" ]] || return 0

	require_cmd yq
	if [[ ! -v FAR_CONFIG ]]; then
		local plan_far_path
		plan_far_path="$(yq e -r '.overrides."TR-VIRT-007".far_config // ""' -- "${selected_plan}")"
		[[ "${plan_far_path}" == /far-config.json ]] || return 0
	fi

	validate_far_config
	local manifest
	manifest="$(realpath -e -- "${far_config}")"
	staged_plan="$(mktemp --suffix=.yaml "${TMPDIR:-/tmp}/harness-host-plan.XXXXXX")"
	HARNESS_HOST_FAR_CONFIG="${manifest}" yq e \
		'.overrides."TR-VIRT-007".far_config = strenv(HARNESS_HOST_FAR_CONFIG)' \
		-- "${selected_plan}" >"${staged_plan}"
	plan="${staged_plan}"
}

prepare_run_dir() {
	if [[ -v RUN_DIR ]]; then
		run_dir="${RUN_DIR}"
		if [[ "${run_mode}" == container ]]; then
			mkdir -p -- "${run_dir}"
		fi
	else
		local output_plan="${selected_plan##*/}" output_root
		output_plan="${output_plan%.*}"
		case "${output_plan}" in
		'' | . | ..) output_plan="${plan_name}" ;;
		esac
		output_root="out/${output_plan}"
		mkdir -p -- "${output_root}"
		run_dir="$(mktemp -d -- "${output_root}/$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")"
	fi
	if [[ -n "${run_dir}" ]]; then
		printf 'Run directory: %s\n' "${run_dir}"
	fi
}

case "${run_mode}" in
host)
	launcher=("${BINARY:-bin/harness}")
	require_cmd "${launcher[0]}"
	prepare_host_far_plan
	;;
container)
	require_cmd podman
	[[ -n "${KUBECONFIG:-}" ]] || die "set KUBECONFIG to a readable kubeconfig file"
	launcher=(podman run --rm --network=host --pids-limit=8192 --userns=keep-id --user "$(id -u):$(id -g)")
	launcher+=(-e KUBECONFIG=/kubeconfig)
	mount_input "${KUBECONFIG}" /kubeconfig Z
	mount_input "${catalog}" /inputs/catalog.json z
	mount_input "${backends}" /inputs/backends.yaml Z
	mount_input "${plan}" /inputs/plan.yaml z
	catalog=/inputs/catalog.json
	backends=/inputs/backends.yaml
	plan=/inputs/plan.yaml
	if [[ "${operation}" == run ]]; then
		mount_input "${thresholds}" /inputs/thresholds.json z
		thresholds=/inputs/thresholds.json
		if [[ "${plan_name}" == level3-customer-no-load-80 && -n "${far_config}" ]]; then
			validate_far_config
			mount_input "${far_config}" /far-config.json Z
		fi
	fi
	;;
*) die "RUN_MODE must be container or host" ;;
esac

args=("${operation}" --catalog "${catalog}" --plan "${plan}" --backends "${backends}")
if [[ -n "${BACKEND:-}" ]]; then
	args+=(--backend "${BACKEND}")
fi
if [[ "${operation}" == run ]]; then
	# shellcheck source=smoke-cluster-lease.sh
	source "${run_harness_dir}/smoke-cluster-lease.sh"
	unset SMOKE_CLUSTER_LEASE_KUBECONFIG
	SMOKE_CLUSTER_LEASE_HELD=0
	smoke_cluster_lease_install_traps cleanup_plan_runner
	smoke_cluster_lease_acquire "${plan_name}" "${selected_plan}" "$(smoke_cluster_lease_local_run_id)"
	smoke_cluster_lease_start_renewal_loop
	prepare_run_dir
	if [[ "${run_mode}" == container ]]; then
		launcher+=(-v "$(realpath -e -- "${run_dir}"):/results:Z")
		run_dir=/results
	fi
	args+=(--thresholds "${thresholds}" --workdir "${run_dir}" --output "${run_dir}" --no-attestations --verbose)
fi
if [[ "${run_mode}" == container ]]; then
	launcher+=(-- "${HARNESS_IMAGE-${QUAY_IMAGE}:main}")
fi

"${launcher[@]}" "${args[@]}" >&"${terminal_out}" 2>&"${terminal_err}" {terminal_out}>&- {terminal_err}>&-
