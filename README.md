# bec_log_ingestor

[![Linting](https://github.com/bec-project/bec_log_ingestor/actions/workflows/check-and-lint.yaml/badge.svg)](https://github.com/bec-project/bec_log_ingestor/actions/workflows/check-and-lint.yaml) [![codecov](https://codecov.io/gh/bec-project/bec_log_ingestor/graph/badge.svg?token=B7Mzj4EhzH)](https://codecov.io/gh/bec-project/bec_log_ingestor)

Small service to pull BEC logs and metrics from Redis and push them to Loki and Mimir.

## Build and run

```sh
CGO_ENABLED=0 go build -trimpath -o target/go/bec_log_ingestor ./cmd/bec_log_ingestor
target/go/bec_log_ingestor -c /path/to/bec_log_ingestor.toml
target/go/bec_log_ingestor --config /path/to/bec_log_ingestor.toml --metrics_config /path/to/intervals.toml
```

Use the Go version in `go.mod`. Set `GOOS=linux` and `GOARCH=amd64` or `arm64` to cross-build a standalone Linux binary. macOS is supported for local development.

## Configuration

Use [install/example_config.toml](install/example_config.toml) as a template. Set `enable_logging = false` or `enable_metrics = false` at the top level to disable either service. Both downstream tables and the Redis table remain required. Existing Redis URL credentials, `rediss://`, and HTTP Basic authentication work with this configuration format. For private CAs, install the CA into the service host's trusted certificate store.

Built-in metrics are `cpu_usage_pc`, `ram_used_bytes`, `ram_avail_bytes`, `deployment` and `service_statuses`. Override their polling intervals under `[metrics.intervals]`. Settings in the optional `metrics.user_config_path` file override inline values. Settings from `-m` override both. Supported units are `Millis`, `Secondly`, `Minutely`, `Hourly`, `Daily` and `Weekly`.

```toml
[metrics.intervals]
cpu_usage_pc = { Secondly = 15 }
ram_used_bytes = { Daily = 1 }

[metrics.dynamic]
dynamic_metric = { read_type = { Poll = { Minutely = 15 } }, key = "/user/dynamicmetrics/1" }
dynamic_pubsub_metric = { read_type = "PubSub", key = "/user/dynamicmetrics/2" }
```

Dynamic metrics use the BEC `DynamicMetricMessage` wire format. The ingestor combines the configured metric name and each message key. Python's `DynamicMetricMessage.from_dict` prefixes each key with a hyphen by default.

For dynamic metrics configured as `PubSub`, the ingestor reads the current value with Redis `GET` before subscribing. It confirms the subscription and performs a second lookup to reconcile changes during startup, and repeats this sequence on reconnect. The snapshot retains the publisher's timestamp. Buffered samples older than the snapshot and identical samples at the same timestamp are skipped for the matching series.

## Testing

```sh
go test ./...
mkdir -p target
BEC_LOCAL_INTEGRATION=1 go test -race -coverprofile=target/go-coverage.out ./...
go vet ./...
go test ./beccodec -run '^$' -fuzz '^FuzzDecode$' -fuzztime 30s
```

The real-Redis Go test starts its own `redis-server` over loopback. The [differential suite](tests/differential/README.md) builds on the Rust oracle and uses separate Redis processes and mock HTTP endpoints. Python and Rust are development tools for the comparison. The Go codec lives in [beccodec](beccodec).

## Deployment

The systemd service uses `/usr/local/bin/bec_log_ingestor` and takes its configuration from `/etc/bec_log_ingestor.toml` through systemd credentials. The service uses the existing `bec_log_ingestor` account, waits up to 30 seconds for `redis-cli ping`, and restarts on failure after 30 seconds. The path unit watches the configuration file and invokes `try-restart` when it changes. SLS deployments manage these paths in Puppet.

Build a local RPM with `cargo install --locked cargo-generate-rpm --version 0.21.1` followed by `bash install/build_go_rpm`. The output is in `target/go-rpm/packages`. A release build passes the configured PGP signing key to the same package builder. Run [the EL9 RPM smoke test](tests/deployment/rpm_smoke.sh) against the package and staged binary to verify package contents and run the installed executable as the service account. Keep the existing Rust RPM available until controlled rollout and rollback have both been exercised. See [MIGRATION_REPORT.md](MIGRATION_REPORT.md) for readiness and observed differences.

Published RPM packages are signed by PGP, the corresponding public key is:

```
-----BEGIN PGP PUBLIC KEY BLOCK-----

mDMEaONxxBYJKwYBBAHaRw8BAQdA/Y2oM4wF9kWCHh871tRVkpXD43Kwcv+4hawF
KXSU8wW0NkJFQyBUZWFtIChCRUMgUlBNIHNpZ25pbmcga2V5KSA8YmVjX2NpX3N0
YWdpbmdAcHNpLmNoPoiWBBMWCgA+FiEEzj2vq2b33XAPoA97EO1Yp4CfPg4FAmjj
ccQCGwMFCQHhM4AFCwkIBwIGFQoJCAsCBBYCAwECHgECF4AACgkQEO1Yp4CfPg5H
SQEAxH518nANNuBhiNaWQrcfG0M8MsNv0MPmw8KIu2av3wQBAOTnnx+KSMz3G3FV
pXWNXqodA3hevPmlEGK3p9246DQHuDgEaONxxBIKKwYBBAGXVQEFAQEHQCD0FdIe
KMARufv8f1q1UpHe/VezH5ws0FWyea6b7ow5AwEIB4h+BBgWCgAmFiEEzj2vq2b3
3XAPoA97EO1Yp4CfPg4FAmjjccQCGwwFCQHhM4AACgkQEO1Yp4CfPg4mkwD9GR4+
hFUtIZhCUdQB3ttwcW7TRKF98zthyA+LU+/YDsMBAMXjE/ZlZVgTmKk6tMamLF1R
cX0DclDjhPJgOxT6NZwB
=ATUU
-----END PGP PUBLIC KEY BLOCK-----
```
