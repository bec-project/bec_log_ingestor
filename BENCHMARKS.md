# Rust versus Go benchmarks

The reference is Rust 1.14.6 at `9287bf8c58dc4393e672c87f32eee8b2cd17e2b6`. The measured Go candidate used Go 1.26.11 with `CGO_ENABLED=0`. Both measured Linux amd64 binaries were stripped. The native Rust binary was 9,721,056 bytes and the Go binary was 7,721,122 bytes. The benchmark used Debian 13, Linux 6.18.57 and a shared AMD EPYC host with five visible CPUs and a four-CPU cgroup quota. The initial unstripped Rust release was 12,823,928 bytes. A separate log-only idle snapshot reached 6,684 KiB RSS.

```sh
cargo build --locked --release
mkdir -p target/go
cp target/release/bec_log_ingestor target/go/bec_log_ingestor-rust-reference
strip -s target/go/bec_log_ingestor-rust-reference
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o target/go/bec_log_ingestor ./cmd/bec_log_ingestor
python -B tests/differential/benchmark.py \
  --rust target/go/bec_log_ingestor-rust-reference --candidate target/go/bec_log_ingestor \
  --duration 5 --repeat 2 --output target/go/benchmarks.json
python -B tests/differential/benchmark.py \
  --rust target/go/bec_log_ingestor-rust-reference --candidate target/go/bec_log_ingestor \
  --scenario normal --duration 120 --output target/go/soak.json
```

The runner starts isolated Redis and mock HTTP endpoints for each executable. It sends mixed BEC logs and dynamic metrics. It counts deliveries during the offer window and continues recording latency across the subsequent drain. Latency starts at fixture submission and ends at receipt by the mock. CPU is the percentage of one core for the ingestor process. The table reports medians of two repetitions and uses Rust → Go ordering.

| Workload | Offered logs/s | Delivered logs/s during offer | CPU | Median RSS KiB | Peak RSS KiB | Log p50 / p95 / p99 ms |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Idle | 0 | 0 → 0 | 0.5% → 0.4% | 9,288 → 9,050 | 9,288 → 9,118 | — |
| Normal | 500 | 500 → 500 | 5.9% → 8.2% | 9,658 → 13,544 | 9,912 → 13,896 | 14 / 29 / 59 → 13 / 34 / 63 |
| Peak | 4,000 | 3,528 → 3,570 | 10.8% → 16.3% | 11,668 → 13,346 | 12,036 → 14,082 | 438 / 782 / 810 → 417 / 705 / 719 |
| Overload | 12,000 | 3,710 → 4,019 | 12.5% → 16.6% | 11,550 → 13,280 | 12,158 → 14,402 | 5,659 / 10,621 / 11,041 → 4,877 / 9,092 / 9,487 |
| Backpressure, 100 ms per Loki request | 2,500 | 785 → 800 | 4.4% → 6.0% | 11,318 → 13,136 | 11,434 → 13,968 | 5,441 / 10,352 / 10,782 → 5,302 / 10,098 / 10,518 |

Both binaries delivered all offered logs and dynamic events, and every run drained. The observed throughput under saturation includes backlog. It does not establish a maximum sustainable deployment rate. Median drain time in the overload test was 11.22 s for Rust and 9.63 s for Go. With the slower Loki endpoint it was 10.95 s and 10.71 s. Idle startup to first downstream request was 29.5 ms and 7 ms. After Redis became ready, log delivery resumed in 368 ms and 202 ms, and Pub/Sub was ready in 4,503 ms and 4,394 ms. Treat startup and recovery values as shared-host samples.

Go used more CPU and memory at normal load. A decoder microbenchmark measured 9.2 µs, 6.5 KiB and 152 allocations per typical log. Nested value and map decoding accounted for roughly 72% of sampled allocation space. That identifies a target for optimization if beamline measurements show CPU or memory pressure. The measured queue keeps publisher memory bounded, and the 8,192-event differential case exercised admission past capacity.

Raw runs with binary hashes are in `target/go/benchmarks.json`. The profile can be reproduced with `go test ./beccodec -run '^$' -bench BenchmarkDecodeLog -benchmem`. These measurements reflect the service code before a final CLI parser change. The throughput sweep uses the final CLI build.

## Stability run

At 500 offered logs/s for 120 seconds, each implementation delivered all 60,000 unique logs and 6,000 dynamic events. Both finished with no Redis backlog. Rust used 4.98% of one core and Go used 8.33%. Median RSS was 10,200 KiB for Rust and 13,796 KiB for Go. Peak RSS was 10,320 KiB and 14,548 KiB. Rust's median RSS across time quartiles was 9,836 / 10,200 / 10,200 / 10,248 KiB. Go's was 13,640 / 13,824 / 13,836 / 13,822 KiB. Go's memory settled after the first quartile in this run.

Log p50 / p95 / p99 was 12.6 / 22.6 / 36.6 ms for Rust and 12.3 / 22.8 / 50.0 ms for Go. Dynamic-event p50 / p95 / p99 was 14 / 24 / 30 ms and 15 / 26 / 34 ms. This was a single two-minute run per binary on the shared host. It establishes short-run stability under load. Multi-hour beamline stability remains a deployment validation item. Raw results are in `target/go/soak.json`.

## Short capacity sweep

The final Go build and the same Rust binary also ran one eight-second round per rate. Every run delivered all offered messages. At 3,200 logs/s both matched the offer throughout the window. Beyond that rate the short samples began to distinguish delivery lag, with Go closest to keeping up at 4,000 logs/s. Repeat near the inflection point with representative downstream latency before assigning a sustained capacity limit.

| Offered logs/s | Delivered logs/s, Rust → Go | Log p99 ms, Rust → Go | Drain after offer, Rust → Go |
| ---: | ---: | ---: | ---: |
| 2,500 | 2,500 → 2,494 | 28 → 66 | 1 → 21 ms |
| 3,200 | 3,200 → 3,200 | 34 → 54 | 1 → 1 ms |
| 3,600 | 3,589 → 3,591 | 164 → 72 | 22 → 21 ms |
| 4,000 | 3,925 → 3,998 | 175 → 43 | 142 → 20 ms |

Reproduce with `--scenario normal --normal-rate RATE --duration 8` and the commands above, with the final Go binary supplied as `--candidate`. Raw results and executable digests are in `target/go/rate-*.json`.

The final Go binary also completed a five-minute run at 500 logs/s. It delivered 150,000 unique logs and 15,000 dynamic events with zero residual backlog. Median RSS was 13,872 KiB with quartiles of 13,800 / 13,860 / 13,884 / 13,936 KiB and a 14,560 KiB peak. CPU was 8.57% of one core. Log p50 / p95 / p99 was 12.4 / 24.4 / 54.9 ms. The additional run used the same normal workload on a shared host while local validation was in progress. Raw results are in `target/go/soak-go-300.json`. Repeat the normal scenario with `--duration 300` for the same workload.
