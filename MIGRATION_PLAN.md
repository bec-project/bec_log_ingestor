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

## Architectural decisions

- The logging worker reads one Redis batch at a time and retains IDs until Loki accepts it or permanently rejects it. The worker preserves reference cursor behavior and leaves interrupted batches pending for replay.
- A metrics supervisor owns the collector goroutines. It passes immutable samples through a bounded channel to one Mimir publisher. Cancellation closes Redis connections and subscriptions to unblock I/O and waits for workers to return.
- go-redis provides Streams, ACL authentication, TLS, GET and Pub/Sub. The standard library handles HTTP, TLS, cancellation and clocks. Wait groups plus a buffered result channel fit this lifecycle because metrics startup failures can leave logging running.
- go-toml handles existing TOML syntax and vmihailenco handles MessagePack scalars. The reusable codec checks bounds and interprets the BEC envelopes independently of Redis. Protobuf's wire helpers and Snappy implement the small checked-in remote-write schema without generated code in the build.
- Linux reads procfs to match sysinfo counter and memory definitions. gopsutil supplies local development values on other platforms. Local Redis subprocesses provide deterministic state for differential tests, so the Go test build does not need testcontainers. The pinned Rust tests retain their original testcontainers dependencies.
- The RPM uses the existing assets and scriptlets with Go-specific staging. The signing and registry workflow remain available for an approved release. The Rust implementation and its Cargo lockfile stay available for comparison and rollback.
