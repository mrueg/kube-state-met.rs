#!/usr/bin/env bash
# Builds both implementations and the fake API server, runs the end-to-end
# benchmark (tools/bench) and the criterion micro-benchmarks.
# Usage: bench/run.sh [--scales 1000,10000] [--scrapes 30] [--rounds 3] [--json out.json] [--no-micro]
# (other options go to tools/bench)
set -euo pipefail
cd "$(dirname "$0")/.."
GO_SRC="${KSM_GO_SRC:-../kube-state-metrics}"
micro=1
args=()
for a in "$@"; do
  if [[ "$a" == "--no-micro" ]]; then micro=0; else args+=("$a"); fi
done
export PATH="$HOME/.rustup/toolchains/stable-x86_64-unknown-linux-gnu/bin:$PATH"
cargo build --release -q -p kube-state-metrics -p fake-apiserver
mkdir -p target/ksm-go
(cd "$GO_SRC" && go build -o "$OLDPWD/target/ksm-go/kube-state-metrics" .)
(cd tools/bench && go build -o ../../target/ksm-bench .)
if [[ $micro == 1 ]]; then
  cargo bench -q -p ksm-stores --bench generate -- --noplot > target/criterion-summary.txt 2>&1 || true
  args+=(--micro target/criterion-summary.txt)
fi
target/ksm-bench "${args[@]}"
