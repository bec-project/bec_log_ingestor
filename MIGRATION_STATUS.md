# Migration status

The Go candidate is implemented alongside the Rust reference. The work is committed locally on the `work` branch. Controlled deployment validation remains open.

| Milestone | Status | Evidence |
| --- | --- | --- |
| M0 Reference | Verified | Pinned Rust at `9287bf8c58dc4393e672c87f32eee8b2cd17e2b6`. The original suite and a loopback-only test copy passed 47 tests each. |
| M1 Harness | Verified | Isolated Redis, Loki and Mimir differential runner and Linux process benchmark runner. |
| M2 Config and codec | Verified on test corpus | Existing TOML examples and precedence, map and positional MessagePack, numeric boundaries, malformed messages and fuzzing. |
| M3–M4 Redis and Loki | Verified on test corpus | Authenticated Redis 8 and Redis 5.0.14, Redis 8 TLS, selected stream and pending replay, ACK policy, timestamp rescue, retries and outage recovery. |
| M5–M6 Metrics | Verified on test corpus | Decoded Mimir remote write, date and value conversions, polling, Pub/Sub, deployment labels and built-ins. |
| M7 Lifecycle | Verified on test corpus | Independent services, startup exits, cancellation and goroutine-leak test, race detector and slow-downstream cases. |
| M8 Performance | In progress | Matched runs, capacity sweep and 120-second paired soak completed. Five-minute final Go soak delivered all 150,000 logs and 15,000 dynamic events. |
| M9 Deployment | Partially verified | Static amd64 and arm64 binaries, macOS cross-build, Ed25519 RPM verification and service-account execution on Rocky 9.9. All three units passed static verification on Red Hat UBI 9.9 and Debian. Live RHEL 9 systemd restart and credential delivery are open because the UBI runtime has read-only cgroups. |
| M10 Independent review | Reviewed with open deployment gate | Review findings fixed for RPM payload provenance, cross-origin redirect credentials, HTTP acknowledgement timing, and malformed decoder allocations. |

See [FEATURE_PARITY.md](FEATURE_PARITY.md) for verification scope and [MIGRATION_REPORT.md](MIGRATION_REPORT.md) for rollout constraints.

Focused service review follow-up fixed four findings in Go. ACK retries retain
the original stream, metrics startup retries Redis, timestamp rescue is bounded,
and Pub/Sub confirms subscription then reconciles its snapshot. A second pass
also reset the cursor when reconnecting to a different log stream. Regression
checks cover startup recovery in both service modes, wrong-stream ACK prevention,
a deterministic subscription handoff, and repeated timestamp rejection.
