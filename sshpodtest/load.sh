#!/usr/bin/env bash
set -Eeuo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
: "${KUBECTL:=kubectl}"
duration=${1:-60}; rate=${2:-10}; max_concurrent=${3:-30}
[[ $duration =~ ^[1-9][0-9]*$ && $rate =~ ^[1-9][0-9]*$ && $max_concurrent =~ ^[1-9][0-9]*$ ]] || { echo 'usage: load.sh DURATION_SECONDS EVENTS_PER_SECOND MAX_CONCURRENT_EVENTS' >&2; exit 2; }
mkdir -p logs
run_stamp=$(date -u +%Y%m%dT%H%M%SZ)
exec > >(tee -a "logs/load-${run_stamp}.log") 2>&1
pod=ssh-test-pod; ns=aaa-sshpodtest-system; user=${TARGET_USER:-sshpodtest}; password=${TARGET_PASSWORD:-sshpodtest-password}
targets=(ssh-target.aaa-sshpodtest-target-1.svc.cluster.local ssh-target.aaa-sshpodtest-target-2.svc.cluster.local ssh-target.aaa-sshpodtest-target-3.svc.cluster.local)
echo "Launching $rate events/sec for ${duration}s; max concurrent events: $max_concurrent"
"$KUBECTL" exec -i -n "$ns" "$pod" -- env \
  "LOAD_DURATION=$duration" "LOAD_RATE=$rate" "TARGET_USER=$user" \
  "TARGET_PASSWORD=$password" "MAX_CONCURRENT=$max_concurrent" "LOAD_TARGETS=${targets[*]}" /bin/bash -s <<'REMOTE'
set -u
duration=${LOAD_DURATION:?}
rate=${LOAD_RATE:?}
max_concurrent=${MAX_CONCURRENT:?}
user=${TARGET_USER:?}
password=${TARGET_PASSWORD:?}
read -r -a targets <<< "${LOAD_TARGETS:?}"
start=$(date +%s)
end=$((start + duration))
next_ns=$(date +%s%N)
events=0
active=0

event() {
  local target
  for target in "${targets[@]}"; do
    ping -c 1 -W 2 "$target" >/dev/null 2>&1 &
    sshpass -p "$password" ssh -n -p 2222 -o ConnectTimeout=2 -o StrictHostKeyChecking=no "$user@$target" true >/dev/null 2>&1 &
  done
  wait
}

while (( $(date +%s) < end )); do
  while (( active >= max_concurrent )); do
    wait -n || true
    active=$((active - 1))
  done
  event &
  active=$((active + 1))
  events=$((events + 1))
  next_ns=$((next_ns + 1000000000 / rate))
  now=$(date +%s%N)
  sleep_ns=$((next_ns - now))
  if (( sleep_ns > 0 )); then sleep "0.$(printf '%09d' "$sleep_ns")"; fi
done
while (( active > 0 )); do
  wait -n || true
  active=$((active - 1))
done
echo "$(date -u +%FT%H:%M:%SZ) launched_events=$events target_count=${#targets[@]} async_requests=$((events * ${#targets[@]} * 2)) max_concurrent_events=$max_concurrent"
REMOTE
