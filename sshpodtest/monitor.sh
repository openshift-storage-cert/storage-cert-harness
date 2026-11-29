#!/usr/bin/env bash
set -Eeuo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
: "${KUBECTL:=kubectl}"
interval=${MONITOR_INTERVAL:-5}; duration=${1:-0}; ns=aaa-sshpodtest-system; pod=ssh-test-pod
mkdir -p logs
stamp=$(date -u +%Y%m%dT%H%M%SZ); run_log="logs/monitor-${stamp}.log"; log_file="logs/ssh-test-pod-${stamp}.log"; metrics="logs/ssh-test-pod-${stamp}.metrics"
exec > >(tee -a "$run_log") 2>&1
"$KUBECTL" logs -n "$ns" "$pod" --timestamps --follow >"$log_file" 2>&1 & logs_pid=$!
trap 'kill "$logs_pid" 2>/dev/null || true; "$KUBECTL" get events -A --sort-by=.lastTimestamp >"logs/ssh-test-pod-${stamp}.events" 2>&1 || true; "$KUBECTL" describe pod -n "$ns" "$pod" >"logs/ssh-test-pod-${stamp}.describe" 2>&1 || true' EXIT INT TERM
echo "timestamp,pod,cpu,memory" >"$metrics"
echo "Monitoring $pod; interval=${interval}s; duration=${duration:-0}s"
started=$(date +%s)
while :; do
  date -u +%FT%TZ
  "$KUBECTL" top pod -n "$ns" "$pod" --no-headers 2>/dev/null | awk -v ts="$(date -u +%FT%TZ)" '{print ts","$1","$2","$3}' | tee -a "$metrics" || true
  "$KUBECTL" get pod -n "$ns" "$pod" -o wide || true
  (( duration > 0 && $(date +%s) - started >= duration )) && break
  sleep "$interval"
done
