# Feature parity inventory

| Area | Reference contract | Go verification |
| --- | --- | --- |
| CLI | Required -c/--config, optional -m/--metrics_config, version and help. Missing file exits 1. | Pending |
| TOML | Redis, Loki and metrics tables required. CLI intervals override referenced intervals, which override inline intervals. Missing referenced file is tolerated. | Pending |
| Redis | URL authentication and TLS, eight log setup attempts starting at 300 ms exponential delay. | Pending |
| Log stream | Prefer user/log to info/log. Create group at zero, read own pending entries, then fresh entries. | Pending |
| Malformed logs | ACK missing data immediately. Replace a batch containing malformed data with one synthetic log. Cursor prioritizes skipped IDs. | Pending |
| Loki | Group JSON by level and service. Preserve hostname, beamline, exception and file metadata. Seconds convert to saturating signed nanoseconds. | Pending |
| HTTP | Basic auth, 30 s timeout, 429 and eligible 5xx retry, 5 s backoff, exit 69 after three attempts. Timestamp-too-old responses trigger retimestamping. | Pending |
| Permanent rejection | Loki ACKs and stops. Mimir drops and continues. Both have body substring exceptions for 5xx retry. | Pending |
| Mimir | Snappy block protobuf, up to 100 series per push, millisecond timestamps. | Pending |
| Dynamic metrics | GET or Pub/Sub. Infer type from nested value. Append suffix verbatim. Emit one-hot samples for strings with possible values. Polling and Pub/Sub use different submetric labels. | Pending |
| Built-ins | CPU, used and available memory, deployment versions and 30 service status series. Dynamic definitions override built-in names. | Pending |
| Status codec | Named variants work. Numeric variant indices 0, 1, 2, 3 decode as RUNNING, BUSY, IDLE, ERROR. Negative indices fail. | Pending |
| Lifecycle | Metrics require Redis at startup. Watchdog restarts failed collectors. Rust uses process-default signal behavior. | Pending |
| Deployment | Existing systemd credentials, config watch, restart policy, service user, RPM paths and signing. | Pending |
