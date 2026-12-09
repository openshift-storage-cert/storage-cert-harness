#!/usr/bin/env bash
set -euo pipefail

# Stop a local harness container and remove only its dedicated smoke namespaces.
# Usage:
#   KUBECONFIG=/path/to/kubeconfig ./ci/scripts/stop-harness-smoke.sh
#   ./ci/scripts/stop-harness-smoke.sh /path/to/kubeconfig
#   CONTAINER_ID=... KUBECONFIG=/path/to/kubeconfig ./ci/scripts/stop-harness-smoke.sh

kubeconfig="${KUBECONFIG:-${1:-}}"
if [[ -z "${kubeconfig}" ]]; then
  echo "usage: KUBECONFIG=/path/to/kubeconfig $0" >&2
  echo "   or: $0 /path/to/kubeconfig" >&2
  exit 2
fi

if [[ ! -r "${kubeconfig}" ]]; then
  echo "error: kubeconfig is not readable: ${kubeconfig}" >&2
  exit 2
fi

if ! command -v podman >/dev/null 2>&1; then
  echo "error: podman is required" >&2
  exit 2
fi
if ! command -v oc >/dev/null 2>&1; then
  echo "error: oc is required" >&2
  exit 2
fi

container_id="${CONTAINER_ID:-}"
if [[ -z "${container_id}" ]]; then
  container_id="$(podman ps --format '{{.ID}}\t{{.Image}}\t{{.Command}}' | awk -F '\t' '$2 ~ /storage-cert-harness/ && $3 ~ /run --catalog/ {print $1; exit}')"
fi

if [[ -n "${container_id}" ]]; then
  echo "stopping harness container: ${container_id}"
  podman stop "${container_id}" >/dev/null 2>&1 || true
  podman rm "${container_id}" >/dev/null 2>&1 || true
else
  echo "no running storage-cert-harness container found"
fi

namespaces=(
  storage-cert-vmsnapshot
  harness-smoke-snap
  harness-smoke-virt-019
  fio-latency-1
  fio-latency-2
  fio-latency-3
)

for namespace in "${namespaces[@]}"; do
  echo "deleting smoke namespace: ${namespace}"
  oc --kubeconfig "${kubeconfig}" delete namespace "${namespace}" --ignore-not-found --wait=false
done

echo "smoke harness stopped and cleanup requested"
