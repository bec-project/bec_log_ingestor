# Migration plan

The executable oracle is Rust 1.14.6 at 9287bf8c58dc4393e672c87f32eee8b2cd17e2b6. Keep the Rust source, lockfile and schemas executable. The companion BEC Python checkout is 2575a1242ef6a9a4d9d4c42807041aff1b8d1505.

| Milestone | Verification gate |
| --- | --- |
| M0 Reference | Source inventory, Rust tests and baseline |
| M1 Harness | Local Redis and HTTP captures with semantic comparison |
| M2 Config and codec | Existing TOML, Python fixtures and fuzzing |
| M3–M4 Redis and Loki | Pending replay, malformed batches, ACKs and retries |
| M5–M6 Mimir and collectors | Protobuf, Snappy, status, system and dynamic metrics |
| M7 Lifecycle | Isolation, failure recovery, backpressure and cancellation |
| M8 Benchmarks | Paired latency, throughput, memory and recovery |
| M9 Packaging | Cross-build, RPM metadata and RHEL 9 systemd validation |
| M10 Readiness | Independent review and rollout assessment |

Keep the Go codec independent of the ingestion service. Evaluate go-redis, vmihailenco MessagePack, go-toml, protobuf, Snappy and system metrics against the reference. Use standard-library HTTP and context cancellation, bounded queues, and isolated Redis subprocesses for comparison.
