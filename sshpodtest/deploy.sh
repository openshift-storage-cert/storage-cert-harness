#!/usr/bin/env bash
set -Eeuo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
: "${KUBECTL:=kubectl}"
: "${TARGET_IMAGE:=quay.io/virtarraycert/ci_tools:sshpodtest-target-v2}"
mkdir -p logs
run_stamp=$(date -u +%Y%m%dT%H%M%SZ)
exec > >(tee -a "logs/deploy-${run_stamp}.log") 2>&1

"$KUBECTL" apply -f manifests/ssh-pod.yaml
sed "s#TARGET_IMAGE_PLACEHOLDER#${TARGET_IMAGE}#g; s#sshpodtest-password#${TARGET_PASSWORD:-sshpodtest-password}#g" manifests/targets.yaml | "$KUBECTL" apply -f -
"$KUBECTL" rollout status -n aaa-sshpodtest-target-1 deployment/ssh-target --timeout=180s
"$KUBECTL" rollout status -n aaa-sshpodtest-target-2 deployment/ssh-target --timeout=180s
"$KUBECTL" rollout status -n aaa-sshpodtest-target-3 deployment/ssh-target --timeout=180s
"$KUBECTL" wait -n aaa-sshpodtest-system --for=condition=Ready pod/ssh-test-pod --timeout=180s
echo "SSH pod and three targets are ready"
