#!/usr/bin/env bash
set -Eeuo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
: "${CONTAINER_ENGINE:=podman}"
: "${TARGET_IMAGE:=quay.io/virtarraycert/ci_tools:sshpodtest-target-v2}"
: "${TARGET_PASSWORD:=sshpodtest-password}"
mkdir -p logs
run_stamp=$(date -u +%Y%m%dT%H%M%SZ)
exec > >(tee -a "logs/build-image-${run_stamp}.log") 2>&1

"$CONTAINER_ENGINE" build --pull=missing --build-arg "TARGET_PASSWORD=$TARGET_PASSWORD" -f target-image/Containerfile -t "$TARGET_IMAGE" target-image
echo "Built $TARGET_IMAGE"
echo "Push it to a registry reachable by cluster nodes before deployment if needed."
