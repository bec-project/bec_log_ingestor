# Rust oracle and differential testing

Build the pinned Rust commit and the Go candidate. The reference is
`9287bf8c58dc4393e672c87f32eee8b2cd17e2b6`. A clean working tree at the
reference can be built with `cargo build --locked --release`. Rust sources
remain available in the migration checkout. Build dependencies include
Clang, CMake, and protoc. The harness requires Redis, Python 3.10 or newer,
and the Snappy shared library. Python is a test dependency only.

```sh
python -m pip install -r tests/differential/requirements.txt
python -B tests/differential/run.py \
    --rust target/release/bec_log_ingestor \
    --candidate /path/to/bec_log_ingestor
```

Omit `--candidate` to exercise the oracle alone. Pass `--scenario` once
per requested scenario. The `timeout` scenario is opt-in and takes about
35 seconds per binary. Both executables must run on the same host. The
test starts its own password-protected Redis and HTTP capture server on
loopback for each process and removes temporary state after each case.

- `semantic` checks stream preference, acknowledgments, record validation,
  malformed batch substitution, nested BEC envelopes, integer boundaries,
  non-finite metric values, timestamps, two polling rates, Pub/Sub, system
  measurements, service labels, authentication, and remote-write headers.
- `positional` checks compact serde structs and JSON rendering of floating values.
- `invalid_codec` checks non-JSON exception content and invalid metric metadata.
- `pending` checks fallback to `info/log`, replay of the configured consumer's
  pending entries, and acknowledgement of a trimmed stream entry.
- `failure` checks timestamp rescue and acknowledgement of a permanent
  Loki failure before the service exits.
- `response_body` checks acknowledgement after successful headers while the
  downstream response body is delayed.
- `retry` checks Loki retry payload and timing, acknowledgement after delayed
  success, and recovery after a non-retryable Mimir response.
- `startup` checks missing and malformed configuration, disabled services,
  with both services disabled. Metrics-only Redis startup recovery is checked by the Go-specific reliability case.
- `startup_logs` checks logging startup when Redis appears after the process.
- `watchdog` checks collector restart and a dynamic definition overriding a built-in.
- `recovery` checks authenticated Redis restart, log ordering under high
  load and slow downstream response, and polling and Pub/Sub reconnection.
- `shutdown` checks exit and the Redis pending count during a delayed push.
- `mimir_retry` checks timestamp rescue followed by a retryable Mimir
  error and checks for identical samples across retries.
- `backpressure` checks loss and ordering for 8,192 Pub/Sub updates while
  the first Mimir request is blocked.
- `tls` uses an ephemeral private CA to test authenticated Redis over TLS
  and HTTPS to both downstreams. It requires `openssl` and a TLS-enabled
  Redis build. This scenario is opt-in.
- `timeout` checks the 30-second downstream deadline and subsequent
  five-second retry delay.

HTTP payloads are decoded to semantic rows before comparison. Tests
validate receipt-relative bounds before replacing service-generated wall
clock values, and validate the expected physical range of system metrics
before replacing their varying values. The log recovery case checks full
ordering. The semantic case normalizes stream batching and label order.
It compares unique repeated polling rows over the sampling window and
independently tests poll cadence and exact Pub/Sub event counts.

## Comparative process benchmarks

The benchmark runner uses Linux procfs and the same loopback infrastructure.
It offers mixed BEC logs and dynamic metrics to both executables. Samples
include wall-clock latency percentiles, CPU as a percentage of one logical
core, startup time to the first downstream request, resident and peak
resident memory, delivery counts, and time to clear the backlog. Payload
latency includes Redis submission and captures arrival at the mock server.
CPU and memory describe the ingestor process only.

```sh
python -B tests/differential/benchmark.py \
    --rust target/release/bec_log_ingestor \
    --candidate /path/to/bec_log_ingestor \
    --repeat 3 --duration 15 --output /tmp/bec-benchmarks.json
```

The runner alternates binary order on successive repetitions and records
the binary hashes and sizes. It offers 500, 4,000, and 12,000 logs per second
in the normal, peak, and overload cases. Backpressure adds 100 ms to each
Loki response while offering 2,500 logs per second. The recovery case
restarts Redis and measures the interval from readiness to the first
forwarded log and restored Pub/Sub subscription. Select one or more
scenarios with `--scenario`. Use `--scenario normal --duration 300` for a
five-minute sample and compare median RSS by time quartile for memory trends.
Use `--normal-rate` with `--scenario normal` to sweep throughput at different offered rates.
Use results from load tests on a representative host to determine a
production capacity limit.


The Go-specific `go_reliability` scenario checks metrics startup recovery and
stream ownership during ACK retry. Run it with `--candidate` alone. Its startup
retry expectation intentionally differs from the pinned Rust reference.
