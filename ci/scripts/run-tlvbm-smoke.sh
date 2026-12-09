#!/usr/bin/env bash
# Validate the TLV bare-metal cluster and run the local harness smoke plan.
# This file is intentionally a local runner; it does not contain credentials.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
kubeconfig="${KUBECONFIG:-/home/nlevanon/workspace/csi-betterment/kubeconfigs/kubeconfig_tlvbm}"
backend="tlvbm"
storage_class="rhos-san-fc"
snapshot_class="csi-trident-volumesnapshotclass"

die() {
	echo "error: $*" >&2
	exit 1
}

command -v oc >/dev/null 2>&1 || die "oc is required"
command -v yq >/dev/null 2>&1 || die "yq is required"
[[ -r "${kubeconfig}" ]] || die "kubeconfig is missing or unreadable: ${kubeconfig}"

oc_args=(--kubeconfig "${kubeconfig}")
if [[ "${KUBECTL_INSECURE_SKIP_TLS_VERIFY:-false}" == "true" ]]; then
	oc_args+=(--insecure-skip-tls-verify=true)
fi

echo "==> validating TLV bare-metal cluster"
oc "${oc_args[@]}" whoami --show-server
nodes="$(oc "${oc_args[@]}" get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{range .status.conditions[?(@.type=="Ready")]}{.status}{end}{"\n"}{end}')"
[[ -n "${nodes}" ]] || die "cluster returned no nodes"
while IFS=$'\t' read -r node ready; do
	[[ -n "${node}" && "${ready}" == "True" ]] || die "node '${node:-<unknown>}' is not Ready"
done <<< "${nodes}"
echo "validation passed: all nodes are Ready"

oc "${oc_args[@]}" get storageclass "${storage_class}" >/dev/null ||
	die "storage class does not exist: ${storage_class}"
oc "${oc_args[@]}" get volumesnapshotclass "${snapshot_class}" >/dev/null ||
	die "snapshot class does not exist: ${snapshot_class}"
echo "validation passed: ${storage_class} and ${snapshot_class} exist"

export YQ_BACKEND="${backend}"
configured_storage="$(yq e -r '.backends[] | select(.name == strenv(YQ_BACKEND)) | .storage_class // ""' "${repo_root}/ci/config/smoke/backends.local.yaml")"
configured_snapshot="$(yq e -r '.backends[] | select(.name == strenv(YQ_BACKEND)) | .snapshot_class // ""' "${repo_root}/ci/config/smoke/backends.local.yaml")"
[[ "${configured_storage}" == "${storage_class}" ]] || die "backend ${backend} has unexpected storage class: ${configured_storage}"
[[ "${configured_snapshot}" == "${snapshot_class}" ]] || die "backend ${backend} has unexpected snapshot class: ${configured_snapshot}"
echo "validation passed: backend ${backend} matches the cluster classes"

echo "==> checking for leftover test namespaces and VMs"
leftover_namespaces="$(oc "${oc_args[@]}" get namespaces -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' |
	awk '$0 ~ /^harness-smoke(-|$)/ || ($0 ~ /^storage-cert-/ && $0 != "storage-cert-ci")')"
[[ -z "${leftover_namespaces}" ]] || {
	echo "leftover test namespaces:" >&2
	echo "${leftover_namespaces}" >&2
	die "remove or confirm these namespaces before starting smoke"
}
vm_count="$(oc "${oc_args[@]}" get vm -A --no-headers 2>/dev/null | wc -l | tr -d ' ')"
[[ "${vm_count}" == "0" ]] || die "${vm_count} VirtualMachine resources already exist"
echo "validation passed: no leftover test namespaces or VirtualMachines"

echo "==> staging TLV backend and starting smoke"
mkdir -p "${repo_root}/work"
cp -f "${repo_root}/ci/config/smoke/backends.local.yaml" "${repo_root}/work/backends.local.yaml"
cd "${repo_root}"
BACKEND="${backend}" make smoke-ci KUBECONFIG="${kubeconfig}"
