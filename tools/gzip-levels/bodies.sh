#!/usr/bin/env bash
# Captures /metrics bodies of different shape for tools/gzip-levels, into DIR:
#   fake-default       the fake API server's generated cluster (10k pods), defaults
#   fake-openmetrics   the same in the OpenMetrics format
#   fake-allowlists    the same with every label and annotation allow-listed
#                      (kube_*_labels and kube_*_annotations)
#   fake-pods          only pods
#   fake-no-pods       every generated resource but pods
#   kind               (--kind) a kind + kwok cluster with 10k pods
#                      (tools/kind-kwok-bench/cluster.sh, one control plane)
# Usage: [KSM=BINARY] tools/gzip-levels/bodies.sh [--kind] DIR
# KSM is the kube-state-metrics binary that serves /metrics (default: this
# repository's build; the Go one takes the same flags).
# Needs: target/release/fake-apiserver, curl; kind, kubectl, docker for --kind.
set -euo pipefail
cd "$(dirname "$0")/../.."

kind=0
if [[ "${1:-}" == "--kind" ]]; then kind=1; shift; fi
out="$(mkdir -p "$1" && cd "$1" && pwd)"
PODS=10000
ksm="${KSM:-target/release/kube-state-metrics}"
pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT

# capture NAME KUBECONFIG METRIC COUNT [ACCEPT] -- KSM FLAGS: starts
# kube-state-metrics, waits until /metrics has COUNT METRIC series, saves it.
capture() {
  local name="$1" kc="$2" metric="$3" count="$4" accept="$5"; shift 6
  "$ksm" --kubeconfig "$kc" --port 18080 --telemetry-port 18081 \
    --host 127.0.0.1 --telemetry-host 127.0.0.1 "$@" > "$out/$name.log" 2>&1 &
  local pid=$! n=0
  for _ in $(seq 300); do
    n=$(curl -s 127.0.0.1:18080/metrics | grep -c "^$metric{" || true)
    [[ "$n" -ge "$count" ]] && break
    sleep 1
  done
  if [[ "$n" -lt "$count" ]]; then
    echo "$name: $n of $count $metric" >&2
    tail -20 "$out/$name.log" >&2
    exit 1
  fi
  curl -s -H "Accept: $accept" 127.0.0.1:18080/metrics -o "$out/$name.txt"
  kill $pid; wait $pid 2>/dev/null || true
  echo "$name: $(wc -c < "$out/$name.txt") bytes"
}

target/release/fake-apiserver --listen 127.0.0.1:18443 --kubeconfig-out "$out/kc" \
  --generate "pods=$PODS,deployments=$((PODS/10)),replicasets=$((PODS/5)),services=$((PODS/20)),configmaps=$((PODS/10)),secrets=$((PODS/10)),jobs=$((PODS/50))" \
  > "$out/fake.log" 2>&1 &
pids+=($!)
for _ in $(seq 300); do [[ -s "$out/kc" ]] && break; sleep 0.2; done
[[ -s "$out/kc" ]] || { cat "$out/fake.log"; exit 1; }

text="text/plain"
om="application/openmetrics-text; version=1.0.0"
capture fake-default "$out/kc" kube_pod_info $PODS "$text" --
capture fake-openmetrics "$out/kc" kube_pod_info $PODS "$om" --
capture fake-allowlists "$out/kc" kube_pod_labels $PODS "$text" -- \
  --metric-labels-allowlist='*=[*]' --metric-annotations-allowlist='*=[*]'
capture fake-pods "$out/kc" kube_pod_info $PODS "$text" -- --resources=pods
capture fake-no-pods "$out/kc" kube_configmap_info $((PODS/10)) "$text" -- \
  --resources=configmaps,deployments,jobs,namespaces,nodes,replicasets,secrets,services

if [[ $kind == 1 ]]; then
  # cluster.sh sets its own EXIT trap.
  kill "${pids[@]}" 2>/dev/null || true
  CONTROL_PLANES=1
  source tools/kind-kwok-bench/cluster.sh
  capture kind "$KUBECONFIG" kube_pod_info "$total" "$text" --
fi
