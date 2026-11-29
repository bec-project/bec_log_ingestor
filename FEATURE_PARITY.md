# Feature parity

Rust v1.14.6 at `9287bf8c58dc4393e672c87f32eee8b2cd17e2b6` is the executable oracle. Differential scenarios use identical configurations and compare decoded outbound requests, exit status, delivery counts and Redis pending state as applicable.

| Reference behavior | Go implementation | Automated evidence |
| --- | --- | --- |
| Required `-c/--config`, optional `-m/--metrics_config`, help and version | `cmd/bec_log_ingestor` | `TestCommandExitStatus`, `startup` |
| Redis, Loki and metrics tables, defaults, optional external interval path, override precedence | `internal/config` | `TestExampleAndOverride`, `TestMissingFields`, `startup` |
| Redis URL, password, TLS, selected logging stream and exponential setup backoff | `internal/ingest/service.go`, `logs.go` | `semantic`, `tls`, `pending`, `recovery`. Core Redis cases also passed with 5.0.14. |
| Stream group creation, consumer-owned pending read, forward cursor, ACK after delivery, missing fields and trimmed entries | `internal/ingest/logs.go` | `semantic`, `pending`, `failure`, `shutdown` |
| Malformed log replaces the entire mixed Redis batch with a synthetic error | `beccodec`, `logs.go` | `semantic`, `invalid_codec`, `positional`, `FuzzDecode` |
| Loki stream labels, structured metadata, message ordering within a batch and signed saturated nanosecond timestamps | `lokiBody` | `TestLokiGroupsEveryLogLevel`, `semantic`, `positional`, `retry` |
| Basic authentication and CA trust, 30 s timeout, 429 and eligible 5xx retry, 5 s delay and service exit 69 | `destination.post`, publishers | `TestDownstreamPolicy`, `tls`, `retry`, `mimir_retry`, `timeout` |
| Successful Loki headers trigger ACK, permanent Loki body rejection ACKs and exits, Mimir permanent response drops and continues | `publishLogs`, `publishMetrics` | `response_body`, `failure`, `mimir_retry` |
| Timestamp-too-old response retimestamps a retained batch | Loki and Mimir publishers | `retry`, `mimir_retry` |
| Prometheus remote-write protobuf, Snappy block, millisecond timestamps, 100-series batch, versioned user agent | `remote.go` | `semantic`, `mimir_retry`, `backpressure` |
| Dynamic nested values, signed and unsigned limits, bool/float conversion, NaN and infinity, one-hot strings, suffix concatenation, source timestamps | `beccodec`, `dynamicSeries` | `TestMetricConversion`, `semantic`, `invalid_codec`, `positional`, `FuzzDecode` |
| Dynamic GET and Pub/Sub, configured cadence and polling versus Pub/Sub string labels | `metrics.go` | `semantic`, `recovery`, `backpressure`, `TestServiceCancellationWithRedis` |
| CPU percent, used and available memory, deployment versions and 30 one-hot service statuses | `system_linux.go`, `metrics.go` | `semantic` verifies metric names, labels and host-value ranges. Linux CPU accounting was also compared against sysinfo source. |
| Status variant indices `0` through `3` decode as RUNNING, BUSY, IDLE, ERROR, so Python RUNNING `2` yields IDLE | `beccodec.DecodeStatus` | `TestStatusUsesVariantIndex`, `semantic` |
| Watchdog restarts terminal metric collectors and dynamic names can replace built-ins | `runMetrics` | `watchdog` compares collector recovery and dynamic override. |
| Metrics retries Redis at startup and runs independently of logs | `Run`, `runMetrics` | `startup`, `startup_logs`, `recovery`, `shutdown` |
| Existing service user, paths, config watch, credentials and package signing | `install/`, release workflow | Rocky 9.9 signed RPM installation verifies binary hash, file modes and service user. Static units passed on Red Hat UBI 9.9 and Debian. Live watch, restart and credential delivery are pending. |

System-measured values are checked for valid ranges and units. Wall-clock timestamps are range-checked before normalization. Dynamic producer timestamps and semantic payload fields are compared directly.


The later Go reliability fixes intentionally extend the Rust behavior. See the
Go-specific `go_reliability` scenario and the service integration tests for startup
retry, source-stream ACK ownership, and subscription reconciliation. Repeated
timestamp rejection now terminates the publisher after three such responses.
