#!/usr/bin/env bash
# What protobuf to the API server buys: Go kube-state-metrics as released
# (protobuf), the same Go built to ask for JSON, and kube-state-met.rs (JSON),
# each started against the same kind + kwok cluster (cluster.sh, one control
# plane so a single API server serves every request). Per run it records the
# API server's CPU from start until all pods are in /metrics plus a settle
# period (minus its idle rate), the bytes it sent (watch events and list
# responses, before compression), the bytes kube-state-metrics received on its connections (ss),
# its CPU and the sync time. Rounds rotate the order.
#
# Usage: tools/kind-kwok-bench/encoding.sh [--pods 5000] [--rounds 3] [--settle 10] [--out FILE]
# Env:   KSM_GO_SRC (default ../kube-state-metrics), RUST_BIN (a built binary instead of
#        cargo build), and cluster.sh's.
# Needs: kind, kubectl, docker, go, cargo, curl, rsync.
set -euo pipefail
export LC_ALL=C
cd "$(dirname "$0")/../.."

PODS=5000
ROUNDS=3
SETTLE=10
OUT=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --pods) PODS="$2"; shift 2 ;;
    --rounds) ROUNDS="$2"; shift 2 ;;
    --settle) SETTLE="$2"; shift 2 ;;
    --out) OUT="$2"; shift 2 ;;
    *) echo "unknown argument $1" >&2; exit 2 ;;
  esac
done
GO_SRC="$(cd "${KSM_GO_SRC:-../kube-state-metrics}" && pwd)"
CONTROL_PLANES=1

# The binaries first, so a build failure doesn't cost a cluster.
bins="$PWD/target/encoding-bench"; mkdir -p "$bins"
echo "== building Go (protobuf, JSON) and Rust"
(cd "$GO_SRC" && go build -o "$bins/go-protobuf" .)
rsync -a --exclude .git "$GO_SRC/" "$bins/src/"
sed 's#config.AcceptContentTypes = "application/vnd.kubernetes.protobuf,application/json"#config.AcceptContentTypes = "application/json"#; s#config.ContentType = "application/vnd.kubernetes.protobuf"#config.ContentType = "application/json"#' \
  "$GO_SRC/pkg/util/utils.go" > "$bins/src/pkg/util/utils.go"
if grep -q protobuf "$bins/src/pkg/util/utils.go"; then
  echo "pkg/util/utils.go still asks for protobuf; the content type lines changed upstream" >&2
  exit 1
fi
(cd "$bins/src" && go build -o "$bins/go-json" .)
[[ -n "${RUST_BIN:-}" ]] || cargo build --release -q -p kube-state-metrics
cp "${RUST_BIN:-target/release/kube-state-metrics}" "$bins/rust-json"

source tools/kind-kwok-bench/cluster.sh

apiserver_metrics() { kubectl get --raw /metrics; }
# CPU seconds of the API server process.
api_cpu() { apiserver_metrics | awk '$1 == "process_cpu_seconds_total" { print $2 }'; }
# Bytes the API server sent: watch event sizes plus list response sizes.
api_bytes() {
  apiserver_metrics | awk '
    $1 ~ /^apiserver_watch_events_sizes_sum/ { s += $2 }
    $1 ~ /^apiserver_response_sizes_sum/ && $1 ~ /verb="LIST"/ { s += $2 }
    END { printf "%.0f\n", s }'
}
proc_cpu() { awk '{ printf "%.2f\n", ($14 + $15) / 100 }' "/proc/$1/stat"; }
# Bytes received on the process' open TCP connections (ss; rchar would miss
# recv(2), which Rust's sockets use).
proc_rx() {
  ss -tinpH state established | awk -v p="pid=$1," '
    index($0, p) { f = 1; next }
    f { if (match($0, /bytes_received:[0-9]+/)) s += substr($0, RSTART + 15, RLENGTH - 15); f = 0 }
    END { printf "%.0f\n", s }'
}
pods_in_metrics() { curl -s "http://127.0.0.1:$1/metrics" 2>/dev/null | grep -c '^kube_pod_info{' || true; }

results="$work/results.tsv"
printf 'variant\tround\tsync_s\tapi_cpu_s\tapi_mb\tksm_read_mb\tksm_cpu_s\n' > "$results"

measure() {
  local variant="$1" round="$2" port=18080 tport=18081
  # The API server's idle rate, to subtract from the run.
  local c0 c1 idle
  c0=$(api_cpu); sleep 10; c1=$(api_cpu)
  idle=$(awk -v a="$c0" -v b="$c1" 'BEGIN { print (b - a) / 10 }')
  local cpu0 bytes0 t0 pid
  cpu0=$(api_cpu); bytes0=$(api_bytes)
  t0=$(date +%s.%N)
  "$bins/$variant" --kubeconfig "$KUBECONFIG" --port $port --telemetry-port $tport \
    --host 127.0.0.1 --telemetry-host 127.0.0.1 > "$work/$variant-$round.log" 2>&1 &
  pid=$!
  local deadline=$(( SECONDS + 600 ))
  while [[ $(pods_in_metrics $port) -lt $total ]]; do
    if [[ $SECONDS -gt $deadline ]] || ! kill -0 $pid 2>/dev/null; then
      echo "$variant never listed all $total pods (log: $work/$variant-$round.log)" >&2
      tail -20 "$work/$variant-$round.log" >&2
      kill $pid 2>/dev/null || true
      exit 1
    fi
    sleep 0.2
  done
  local t1; t1=$(date +%s.%N)
  sleep "$SETTLE"
  local t2 cpu1 bytes1 kcpu kread
  t2=$(date +%s.%N)
  kcpu=$(proc_cpu $pid); kread=$(proc_rx $pid)
  cpu1=$(api_cpu); bytes1=$(api_bytes)
  kill $pid; wait $pid 2>/dev/null || true
  awk -v OFS='\t' -v v="$variant" -v r="$round" -v t0="$t0" -v t1="$t1" -v t2="$t2" \
      -v c0="$cpu0" -v c1="$cpu1" -v idle="$idle" -v b0="$bytes0" -v b1="$bytes1" \
      -v kc="$kcpu" -v kr="$kread" 'BEGIN {
    printf "%s\t%d\t%.2f\t%.2f\t%.1f\t%.1f\t%.2f\n", v, r, t1 - t0, (c1 - c0) - idle * (t2 - t0),
      (b1 - b0) / 1e6, kr / 1e6, kc }' | tee -a "$results"
}

variants=(go-protobuf go-json rust-json)
for (( round = 1; round <= ROUNDS; round++ )); do
  for (( i = 0; i < ${#variants[@]}; i++ )); do
    measure "${variants[$(( (i + round - 1) % ${#variants[@]} ))]}" "$round"
  done
done

# Medians per variant.
report() {
  echo "# Protobuf vs JSON to the API server"
  echo
  echo "Cluster: $source. $ROUNDS rounds, order rotated; each run lasts until all pods are in /metrics, plus ${SETTLE}s."
  echo "API server CPU is the run's CPU minus the idle rate measured just before it; bytes sent are watch events"
  echo "plus list responses, before compression; kube-state-metrics' bytes received are counted per TCP connection (after compression)."
  echo
  echo "| | sync (s) | API server CPU (s) | API server sent (MB) | KSM read (MB) | KSM CPU (s) |"
  echo "|---|---|---|---|---|---|"
  for v in "${variants[@]}"; do
    printf '| %s ' "$v"
    for col in 3 4 5 6 7; do
      awk -F'\t' -v v="$v" -v c=$col 'NR > 1 && $1 == v { print $c }' "$results" | sort -g |
        awk '{ a[NR] = $1 } END { m = (NR % 2) ? a[(NR + 1) / 2] : (a[NR / 2] + a[NR / 2 + 1]) / 2; printf "| %s ", m }'
    done
    echo "|"
  done
  echo
  echo "Every run:"
  echo
  echo '```'
  column -t "$results"
  echo '```'
}
if [[ -n "$OUT" ]]; then report > "$OUT"; cat "$OUT"; else report; fi
