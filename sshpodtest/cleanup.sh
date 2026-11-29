#!/usr/bin/env bash
set -Eeuo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
: "${KUBECTL:=kubectl}"
mkdir -p logs
run_stamp=$(date -u +%Y%m%dT%H%M%SZ)
exec > >(tee -a "logs/cleanup-${run_stamp}.log") 2>&1
"$KUBECTL" delete -f manifests/targets.yaml --ignore-not-found
"$KUBECTL" delete -f manifests/ssh-pod.yaml --ignore-not-found
echo "SSH pod load-test resources deleted"
