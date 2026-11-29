# Protobuf vs JSON to the API server

Cluster: a kind cluster with 1 control-plane node and kwok: 100 fake nodes, 10212 pods (10000 on kwok nodes in 1000 deployments), 500 services, 1000 configmaps, 1000 secrets. 3 rounds, order rotated; each run lasts until all pods are in /metrics, plus 10s.
API server CPU is the run's CPU minus the idle rate measured just before it (noisy at this size);
kube-state-metrics' bytes received are counted per TCP connection, as gzipped on the wire.

| | sync (s) | API server CPU (s) | KSM received (MB) | KSM CPU (s) |
|---|---|---|---|---|
| go-protobuf | 0.78 | 0.63 | 2.8 | 1.00 |
| go-json | 2.35 | 2.01 | 4.0 | 3.20 |
| rust-json | 0.91 | 0.69 | 3.9 | 1.25 |

Every run:

```
variant      round  sync_s  api_cpu_s  ksm_received_mb  ksm_cpu_s
go-protobuf  1      0.79    0.95       3.2              1.06
go-json      1      2.12    0.13       4.1              3.18
rust-json    1      0.91    0.39       3.9              1.25
go-json      2      2.37    2.14       4.0              3.20
rust-json    2      0.92    1.48       3.9              1.29
go-protobuf  2      0.78    0.63       2.8              1.00
rust-json    3      0.90    0.69       3.9              1.18
go-protobuf  3      0.77    -0.44      2.8              0.98
go-json      3      2.35    2.01       4.0              3.22
```

From encoding run 46247038722 (`.github/workflows/encoding.yml`); its API server byte column, since dropped from the script, is left out.
