# Benchmarks

The baseline build is `cargo build --release --locked` at Rust reference commit 9287bf8c58dc4393e672c87f32eee8b2cd17e2b6. Ingestion measurements are pending.

Initial Linux amd64 Rust release build: 12,823,928 bytes before stripping. One idle log-only run with an isolated local Redis, an existing stream and a single skipped seed entry, sampled after two seconds, measured 6,684 KiB RSS and high-water RSS across five threads. This is a preliminary snapshot. Paired measurements and repeated samples remain open.
