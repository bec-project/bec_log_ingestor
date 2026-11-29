#!/usr/bin/env bash
# Verify a candidate RPM in an isolated EL9 container without starting services.
set -euo pipefail
if [[ $# -lt 2 || $# -gt 3 ]]; then
  echo "Usage: $0 RPM BUILT_BINARY [PUBLIC_SIGNING_KEY]" >&2
  exit 2
fi
package=$1
binary=$2
key=${3:-}
expected=$(sha256sum "$binary" | cut -d ' ' -f1)
image=${BEC_EL9_IMAGE:-docker.io/library/rockylinux@sha256:03303863808e9cd79f0c58c833db3e5f9cde9f2abe16804a267b05dc54af86e4}
container=$(docker run -d --network none "$image" sleep 300)
trap 'docker rm -f "$container" >/dev/null' EXIT

docker cp "$package" "$container:/tmp/bec-package.rpm"
if [[ -n "$key" ]]; then
  docker cp "$key" "$container:/tmp/public.asc"
  docker exec "$container" rpm --import /tmp/public.asc
fi

docker exec -i "$container" bash -s -- "$expected" <<'INNER'
set -euo pipefail
cat /etc/redhat-release
rpm -Kv /tmp/bec-package.rpm
rpm -qplv /tmp/bec-package.rpm
rpm -qp --scripts /tmp/bec-package.rpm
# Capture the postinstall commands in this container, which has no live manager.
# RPM sets scriptlet PATH to the system directories.
cat >/usr/bin/systemctl <<'SCRIPT'
#!/bin/sh
printf '%s\n' "$*" >>/tmp/bec-systemctl.log
SCRIPT
chmod 755 /usr/bin/systemctl
rpm -Uvh /tmp/bec-package.rpm
cat >/tmp/bec-systemctl.expected <<'EXPECTED'
daemon-reload
enable --now bec_log_ingestor-config.path
restart bec_log_ingestor.service
EXPECTED
[[ $(</tmp/bec-systemctl.expected) == "$(</tmp/bec-systemctl.log)" ]]
rpm -V bec_log_ingestor
printf '%s  %s\n' "$1" /usr/local/bin/bec_log_ingestor | sha256sum --check
id bec_log_ingestor
runuser -u bec_log_ingestor -- /usr/local/bin/bec_log_ingestor --version
# Exercise the systemd service's CLI form with both upstream tasks disabled.
cat >/tmp/bec-smoke.toml <<'TOML'
enable_logging = false
enable_metrics = false
[redis.url]
url = "redis://127.0.0.1"
port = 6379
[loki]
url = "http://127.0.0.1:1"
auth = { username = "", password = "" }
[metrics]
url = "http://127.0.0.1:1"
auth = { username = "", password = "" }
TOML
code=0
runuser -u bec_log_ingestor -- /usr/local/bin/bec_log_ingestor -c /tmp/bec-smoke.toml || code=$?
test "$code" -eq 69
test -f /lib/systemd/system/bec_log_ingestor.service
test -f /lib/systemd/system/bec_log_ingestor-config.service
test -f /lib/systemd/system/bec_log_ingestor-config.path
INNER
