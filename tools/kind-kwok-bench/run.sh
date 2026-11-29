#!/usr/bin/env bash
# Benchmarks kube-state-metrics (Go) against kube-state-met.rs (Rust) on a
# real, highly available API server: a kind cluster with three control-plane
# nodes behind kind's load balancer, and kwok simulating the nodes, so
# thousands of pods exist without running containers.
#
# Both binaries run on the host against the cluster, one after the other,
# and are measured by tools/bench (sync time, scrape latency, gzip,
# throughput, CPU, memory). The cluster is created for the run and deleted
# afterwards (KEEP=1 keeps it); no other cluster is touched.
#
# Usage: tools/kind-kwok-bench/run.sh [--pods 5000] [tools/bench options...]
# Env:   see cluster.sh (CLUSTER, KWOK_VERSION, CONTROL_PLANES, KEEP, KIND_LOGS)
# Needs: kind, kubectl, docker, go, cargo.
set -euo pipefail
cd "$(dirname "$0")/../.."

PODS=5000
args=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --pods) PODS="$2"; shift 2 ;;
    *) args+=("$1"); shift ;;
  esac
done

source tools/kind-kwok-bench/cluster.sh

bench/run.sh --no-micro --kubeconfig "$KUBECONFIG" --pods "$total" --source "$source" \
  --out bench/RESULTS-kind-kwok.md "${args[@]}"
