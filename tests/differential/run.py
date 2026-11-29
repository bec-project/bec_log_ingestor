#!/usr/bin/env python3
"""Run behavioural scenarios with an isolated Redis and HTTP capture per process."""

import argparse
import contextlib
import dataclasses
import difflib
import http.server
import json
import math
import os
import pathlib
import signal
import shutil
import socket
import ssl
import subprocess
import tempfile
import threading
import time

import msgpack
import redis

from fixtures import dynamic, log, status
from wire import Snappy, remote_write


REFERENCE = "9287bf8c58dc4393e672c87f32eee8b2cd17e2b6"
SYSTEM_METRICS = {"cpu_usage_pc", "ram_used_bytes", "ram_avail_bytes"}
SERVICE_NAMES = ("ScanBundler", "DeviceServer", "ScanServer", "SciHub", "FileWriterManager")
SYNTHETIC = "Error in ingestor processing log messages from Redis! Check log ingestor output for details."
PASSWORD = "test-redis-pass"
SNAPPY = None


def now_ms():
    return time.time_ns() // 1_000_000


def until(condition, description, timeout=8):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        value = condition()
        if value:
            return value
        time.sleep(0.02)
    raise AssertionError(f"timed out waiting for {description}")


def redis_ping(client):
    try:
        return client.ping()
    except redis.exceptions.ConnectionError:
        return False


@dataclasses.dataclass
class Request:
    path: str
    headers: dict
    rows: list
    received: int


class HTTPServer(http.server.ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, policy, retain_requests):
        super().__init__(("127.0.0.1", 0), Handler)
        self.policy = policy
        self.retain_requests = retain_requests
        self.ordinals = {}
        self.requests = []
        self.errors = []
        self.lock = threading.Lock()

    def capture(self):
        with self.lock:
            if self.errors:
                raise AssertionError(self.errors)
            return self.requests[:]


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        try:
            body = self.rfile.read(int(self.headers["Content-Length"]))
            if self.path == "/loki":
                streams = json.loads(body)["streams"]
                rows = [(stream["stream"], *row) for stream in streams for row in stream["values"]]
            elif self.path == "/mimir":
                rows = list(remote_write(SNAPPY.decode(body)))
            else:
                raise ValueError(f"unexpected endpoint {self.path!r}")
            request = Request(self.path, dict(self.headers.items()), rows, now_ms())
            with self.server.lock:
                if self.server.retain_requests:
                    self.server.requests.append(request)
                ordinal = self.server.ordinals.get(request.path, 0) + 1
                self.server.ordinals[request.path] = ordinal
            code, reply, delay, *body_delay = self.server.policy(request, ordinal)
            if delay:
                time.sleep(delay)
            self.send_response(code)
            if body_delay:
                self.send_header("Content-Length", str(len(reply.encode())))
            self.end_headers()
            if body_delay:
                self.wfile.flush()
                time.sleep(body_delay[0])
            if reply:
                self.wfile.write(reply.encode())
        except (BrokenPipeError, ConnectionResetError):
            pass
        except Exception as error:
            with self.server.lock:
                self.server.errors.append(repr(error))
            self.send_error(400)

    def log_message(self, *_):
        pass


def succeed(_request, _ordinal):
    return 204, "", 0


class Environment:
    def __init__(self, directory, server, redis_port, redis_binary, tls):
        self.directory = pathlib.Path(directory)
        self.http = server
        self.redis_port = redis_port
        self.redis_binary = redis_binary
        self.tls = tls
        tls_options = {"ssl": True, "ssl_ca_certs": str(tls.ca)} if tls else {}
        self.client = redis.Redis(
            host="127.0.0.1", port=redis_port, password=PASSWORD,
            protocol=2, socket_timeout=1, socket_connect_timeout=1, **tls_options,
        )
        self.redis_process = None
        self.ingestor = None

    def start_redis(self):
        args = [self.redis_binary, "--bind", "127.0.0.1",
                "--dir", str(self.directory), "--save", "", "--appendonly", "no",
                "--requirepass", PASSWORD]
        if self.tls:
            args += ["--port", "0", "--tls-port", str(self.redis_port), "--tls-auth-clients", "no",
                     "--tls-cert-file", str(self.tls.cert), "--tls-key-file", str(self.tls.key),
                     "--tls-ca-cert-file", str(self.tls.ca)]
        else:
            args += ["--port", str(self.redis_port)]
        with (self.directory / "redis.log").open("ab") as output:
            self.redis_process = subprocess.Popen(args, stdout=output, stderr=subprocess.STDOUT)
        until(lambda: redis_ping(self.client), "isolated Redis")

    def stop(self, process):
        if process is None or process.poll() is not None:
            return
        process.terminate()
        try:
            process.wait(timeout=4)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=2)

    def start_ingestor(self, binary, config):
        cfg = self.directory / "ingestor.toml"
        cfg.write_text(config)
        env = {k: v for k, v in os.environ.items() if not k.lower().endswith("_proxy")}
        env["NO_PROXY"] = "127.0.0.1,localhost"
        if self.tls:
            env["SSL_CERT_FILE"] = str(self.tls.ca)
        with (self.directory / "ingestor.log").open("ab") as output:
            self.ingestor = subprocess.Popen(
                [str(binary), "-c", str(cfg)], cwd=self.directory, env=env,
                stdout=output, stderr=subprocess.STDOUT,
            )

    def config(self, *, logging=True, metrics=True, chunks=16, extra=""):
        host, port = self.http.server_address
        redis_scheme, http_scheme = ("rediss", "https") if self.tls else ("redis", "http")
        return f"""
enable_logging = {str(logging).lower()}
enable_metrics = {str(metrics).lower()}

[redis]
chunk_size = {chunks}
blocktime_millis = 40
consumer_group = "oracle"
consumer_id = "reader"

[redis.url]
url = "{redis_scheme}://:{PASSWORD}@127.0.0.1"
port = {self.redis_port}

[loki]
url = "{http_scheme}://{host}:{port}/loki"
auth = {{ username = "loki", password = "loki-test-pass" }}
chunk_size = 16
beamline_name = "test_beamline"
push_interval = {{ Millis = 25 }}

[metrics]
url = "{http_scheme}://{host}:{port}/mimir"
auth = {{ username = "mimir", password = "mimir-test-pass" }}
watchdog_interval = {{ Secondly = 1 }}
publish_interval = {{ Millis = 25 }}

{extra}
"""

    def entries(self, *values, stream="user/log"):
        with self.client.pipeline() as pipe:
            for value in values:
                fields = {"missing": "data"} if value is None else {"data": value}
                pipe.xadd(stream, fields)
            pipe.execute()

    def requests(self, path):
        return [r for r in self.http.capture() if r.path == path]

    def rows(self, path):
        return [(row, request.received) for request in self.requests(path) for row in request.rows]

    def named(self, name):
        return [(row, received) for row, received in self.rows("/mimir") if row[0]["__name__"] == name]

    def pending(self):
        return self.client.xpending("user/log", "oracle")["pending"]

    def acked(self):
        return self.pending() == 0

    def log(self):
        path = self.directory / "ingestor.log"
        return path.read_text(errors="replace")[-6000:] if path.exists() else ""


@dataclasses.dataclass
class Certificates:
    ca: pathlib.Path
    cert: pathlib.Path
    key: pathlib.Path


def certificates(directory):
    root = pathlib.Path(directory)
    result = Certificates(root / "ca.pem", root / "server.pem", root / "server.key")
    extensions = root / "extensions"
    extensions.write_text("subjectAltName=IP:127.0.0.1\nextendedKeyUsage=serverAuth\n")
    def openssl(*args):
        subprocess.run(["openssl", *args], cwd=directory, check=True, capture_output=True)

    openssl("req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2",
            "-subj", "/CN=BEC Differential Test CA", "-keyout", "ca.key", "-out", str(result.ca),
            "-addext", "basicConstraints=critical,CA:TRUE")
    openssl("req", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=127.0.0.1",
            "-keyout", str(result.key), "-out", "server.csr")
    openssl("x509", "-req", "-in", "server.csr", "-CA", str(result.ca), "-CAkey", "ca.key",
            "-CAcreateserial", "-out", str(result.cert), "-days", "2", "-extfile", str(extensions))
    return result


@contextlib.contextmanager
def isolated(redis_binary, policy=succeed, *, retain_requests=True, tls=False):
    with tempfile.TemporaryDirectory(prefix="bec-differential-") as directory:
        with socket.socket() as port:
            port.bind(("127.0.0.1", 0))
            redis_port = port.getsockname()[1]
        certs = certificates(directory) if tls else None
        with HTTPServer(policy, retain_requests) as server:
            if certs:
                context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
                context.load_cert_chain(certs.cert, certs.key)
                server.socket = context.wrap_socket(server.socket, server_side=True)
            thread = threading.Thread(target=server.serve_forever)
            thread.start()
            env = Environment(directory, server, redis_port, redis_binary, certs)
            try:
                yield env
            except Exception:
                print(env.log(), flush=True)
                redis_log = env.directory / "redis.log"
                if redis_log.exists():
                    print(redis_log.read_text(errors="replace")[-2000:], flush=True)
                raise
            finally:
                env.stop(env.ingestor)
                env.stop(env.redis_process)
                env.client.close()
                server.shutdown()
                thread.join()


def log_rows(env):
    result = []
    for (labels, timestamp, text, metadata), received in env.rows("/loki"):
        if text == SYNTHETIC:
            assert received - 15_000 <= int(timestamp)//1_000_000 <= received + 100, timestamp
            timestamp = "synthetic wall clock"
        result.append([labels, timestamp, text, metadata])
    return result


def assert_headers(requests, expected):
    assert requests, "no requests captured"
    for request in requests:
        headers = {name.lower(): value for name, value in request.headers.items()}
        for name, value in expected.items():
            assert headers.get(name) == value, (name, headers)


def metric_rows(env):
    output = []
    for (labels, value, timestamp), received in env.rows("/mimir"):
        name = labels["__name__"]
        if name in SYSTEM_METRICS or name in {"service_statuses", "deployment"}:
            assert received - 4_000 <= timestamp <= received + 100, (name, timestamp, received)
            timestamp = "sample wall clock"
        if name in SYSTEM_METRICS:
            if name == "cpu_usage_pc":
                assert 0 <= value <= 100, value
            else:
                assert 0 < value and value % 1024 == 0, value
            value = "host measurement"
        elif not math.isfinite(value):
            value = repr(value)
        output.append([labels, value, timestamp])
    return output


def positional(binary, redis_binary):
    """Probe compact serde structs alongside the map encoding used by Python."""
    wrap = lambda name, payload: [["BEC", name, payload]]
    record = [
        ["elapsed", 0.25], {"failure": float("nan"), "detail": "<ok>",
                          "integral": 1.0, "negative_zero": -0.0, "small": 1e-7, "large": 1e16},
        {"nonfinite": float("inf")}, ["file.py", "/file.py"], "handle", ["", "INFO", 20],
        12, "compact serde log", "module", "name", ["process", 5], ["thread", 7], ["time", 15.0],
    ]
    with isolated(redis_binary) as env:
        env.start_redis()
        env.entries(msgpack.packb(wrap("LogMessage", ["info", [record, "test", "text"], {}])))
        env.client.set("metric:compact", msgpack.packb(wrap("DynamicMetricMessage", [
            {}, {"-read": wrap("integer", ["int", 17])}, 124.0,
        ])))
        env.start_ingestor(binary, env.config(extra="""
[metrics.dynamic]
compact = { read_type = { Poll = { Secondly = 5 } }, key = "metric:compact" }
"""))
        until(lambda: env.rows("/loki") and env.acked(), "compact log")
        until(lambda: env.named("compact-read"), "compact dynamic metric")
        logs = log_rows(env)
        assert [row[2] for row in logs] == ["compact serde log"], logs
        return [logs, [sample for sample in metric_rows(env) if sample[0]["__name__"] == "compact-read"]]


def semantic(binary, redis_binary):
    with isolated(redis_binary) as env:
        env.start_redis()
        env.entries(None, log("valid ①", exception={"z": True, "a": "quoted \"value\""}, unexpected=True),
                    log("extreme", timestamp=1e30, line=(1 << 64)-1, level="ERROR"))
        env.entries(log("should ignore the secondary stream"), stream="info/log")
        for service, value in zip(SERVICE_NAMES, (0, 2, -1, "ERROR", 1)):
            key = f"user/services/status/{service}"
            env.client.set(key, status(service, value))
        env.client.set("metric:fast", dynamic({"-i64": -(1 << 63), "-bool": True,
                       "-float": 5.25, "-positive": (1 << 64)-1}))
        env.client.set("metric:slow", dynamic({"-s": {
            "value": "busy", "possible_values": ["idle", "busy"]}}))
        env.start_ingestor(binary, env.config(extra="""
[metrics.dynamic]
fast = { read_type = { Poll = { Millis = 180 } }, key = "metric:fast" }
slow = { read_type = { Poll = { Millis = 370 } }, key = "metric:slow" }
events = { read_type = "PubSub", key = "metric:events" }
"""))
        until(lambda: len(env.rows("/loki")) == 2 and env.acked(), "valid log acknowledgements")
        env.entries(log("same batch loss"), b"\xc1")
        until(lambda: len(env.rows("/loki")) >= 3 and env.acked(), "malformed batch acknowledgement")
        env.entries(log("missing line", missing="line"))
        until(lambda: len(env.rows("/loki")) >= 4 and env.acked(), "missing field acknowledgement")
        until(lambda: env.client.pubsub_numsub("metric:events")[0][1] == 1, "Pub/Sub subscription")
        env.client.publish("metric:events", b"\xc1")
        env.client.publish("metric:events", dynamic({
            "-finite": -0.5, "-infinite": float("inf"), "-nan": float("nan"),
            "-negtime": False, "-legacy": {"value": "legacy"},
            "-mode": {"value": "on", "possible_values": ["off", "on"]},
        }, timestamp=-2.5))
        until(lambda: len(env.named("fast-i64")) >= 5 and len(env.named("slow-s")) >= 6,
              "both polling intervals")
        until(lambda: len(env.named("events-mode")) == 2 and len(env.named("service_statuses")) >= 30,
              "Pub/Sub and service statuses")
        counts = [len(env.named(name)) for name in SYSTEM_METRICS]
        assert counts == [1, 1, 1], f"system metric counts: {counts}"
        for name, low, high in (("fast-i64", 110, 260), ("slow-s", 280, 465)):
            cadence = sorted({received for _, received in env.named(name)})[:3]
            assert len(cadence) == 3, (name, cadence)
            assert low <= (cadence[-1] - cadence[0]) / 2 <= high, (name, cadence)
        assert_headers(env.requests("/loki"), {
            "content-type": "application/json", "authorization": "Basic bG9raTpsb2tpLXRlc3QtcGFzcw=="
        })
        assert_headers(env.requests("/mimir"), {
            "content-type": "application/x-protobuf", "content-encoding": "snappy",
            "authorization": "Basic bWltaXI6bWltaXItdGVzdC1wYXNz",
            "user-agent": "bec_log_ingestor v1.14.6",
        })
        logs = log_rows(env)
        assert len(logs) == 4, logs
        # Every poll must match semantically. Compare unique rows because the observation
        # window straddles different ticks. Cadence and event counts are asserted separately.
        metrics = metric_rows(env)
        event_rows = [m for m in metrics if m[0]["__name__"].startswith("events")]
        non_events = [m for m in metrics if not m[0]["__name__"].startswith("events")]
        assert len(event_rows) == 6, event_rows
        return {"logs": sorted(canonical(row) for row in logs),
                "event_metrics": sorted(canonical(row) for row in event_rows),
                "polled_metrics": sorted({canonical(row) for row in non_events})}


def response_body(binary, redis_binary):
    def policy(_request, _ordinal):
        return 200, "success", 0, 3

    with isolated(redis_binary, policy) as env:
        env.start_redis()
        env.entries(log("acknowledge on successful headers"))
        env.start_ingestor(binary, env.config(metrics=False))
        until(lambda: env.rows("/loki"), "successful Loki response")
        until(lambda: env.acked(), "acknowledgement before response body", timeout=1.5)
        return log_rows(env)


def invalid_codec(binary, redis_binary):
    def modified(payload, rewrite):
        decoded = msgpack.unpackb(payload, raw=False)
        rewrite(decoded["__bec_codec__"]["data"])
        return msgpack.packb(decoded, use_bin_type=True)

    with isolated(redis_binary) as env:
        env.start_redis()
        invalid = modified(log("binary exception"), lambda data: (
            data["log_msg"]["record"].update(exception=b"binary")
        ))
        env.entries(invalid)
        env.client.set("metric:invalid", modified(
            dynamic({"-invalid": True}), lambda data: data.update(metadata=[42])
        ))
        env.start_ingestor(binary, env.config(extra="""
[metrics.dynamic]
poll = { read_type = { Poll = { Millis = 100 } }, key = "metric:invalid" }
"""))
        until(lambda: env.rows("/loki") and env.acked(), "invalid payload acknowledgement")
        time.sleep(0.25)
        logs = log_rows(env)
        assert [row[2] for row in logs] == [SYNTHETIC], logs
        assert not env.named("poll-invalid"), "invalid metric metadata produced a sample"
        return logs


def pending(binary, redis_binary):
    with isolated(redis_binary) as env:
        env.start_redis()
        stream = "info/log"
        env.entries(log("own pending"), log("other pending"), log("deleted pending"), log("new"),
                    stream=stream)
        env.client.xgroup_create(stream, "oracle", id="0")
        env.client.xreadgroup("oracle", "reader", {stream: ">"}, count=1)
        env.client.xreadgroup("oracle", "other", {stream: ">"}, count=1)
        deleted = env.client.xreadgroup("oracle", "reader", {stream: ">"}, count=1)
        env.client.xdel(stream, deleted[0][1][0][0])
        env.start_ingestor(binary, env.config(metrics=False))
        until(lambda: len(env.rows("/loki")) == 2 and
              env.client.xpending(stream, "oracle")["pending"] == 1,
              "pending replay, trimmed acknowledgement and new records")
        rows = log_rows(env)
        assert [row[2] for row in rows] == ["own pending", "new"], rows
        pending_entries = env.client.xpending_range(stream, "oracle", "-", "+", 10)
        assert [entry["consumer"] for entry in pending_entries] == [b"other"], pending_entries
        return rows


def failure(binary, redis_binary):
    def policy(request, ordinal):
        if request.path == "/loki" and ordinal == 1:
            return 400, "entry timestamp too old", 0
        if request.path == "/loki" and ordinal == 3:
            return 500, "unmarshalerDecoder: Value is string", 0
        return succeed(request, ordinal)

    with isolated(redis_binary, policy) as env:
        env.start_redis()
        env.entries(log("retimestamp"))
        env.start_ingestor(binary, env.config(metrics=False))
        until(lambda: len(env.rows("/loki")) >= 2 and env.acked(), "retimestamp and ACK")
        env.entries(log("poison"))
        assert env.ingestor.wait(timeout=8) == 69, env.log()
        assert env.acked(), "poison log was not acknowledged"
        assert not env.requests("/mimir"), "metrics enabled unexpectedly"
        logs = log_rows(env)
        assert len(logs) == 3, logs
        _, received = env.rows("/loki")[1]
        assert received - 2000 <= int(logs[1][1])//1_000_000 <= received + 100, logs[1]
        logs[1][1] = "rescue wall clock"
        return logs


def retry(binary, redis_binary):
    def policy(request, ordinal):
        if request.path == "/loki":
            if ordinal <= 2:
                return 429, "rate limited", 0
            return 204, "", 0.4
        if ordinal == 1:
            return 503, "InstancesCount <= 0", 0
        return 204, "", 0

    with isolated(redis_binary, policy) as env:
        env.start_redis()
        env.entries(log("retry identity"))
        env.client.set("metric:sequence", dynamic({"-counter": 123}))
        env.start_ingestor(binary, env.config(extra="""
[metrics.dynamic]
seq = { read_type = { Poll = { Millis = 120 } }, key = "metric:sequence" }
"""))
        until(lambda: len(env.requests("/loki")) == 1, "initial retryable Loki request")
        until(lambda: len(env.requests("/mimir")) >= 2, "Mimir continuing after permanent failure")
        assert env.pending() == 1, "Loki retriable request acknowledged prematurely"
        until(lambda: len(env.requests("/loki")) == 3 and env.acked(), "retry and delayed Loki success",
              timeout=18)
        requests = env.requests("/loki")
        assert len(requests) == 3
        for prev, next_request in zip(requests, requests[1:]):
            assert next_request.received - prev.received >= 4900, (prev, next_request)
        rows = log_rows(env)
        assert len(rows) == 3 and rows[0] == rows[1] == rows[2], rows
        assert env.named("seq-counter"), "Mimir never recovered"
        return rows


def startup(binary, redis_binary):
    statuses = []
    for config in (None, "invalid TOML", "both disabled"):
        with isolated(redis_binary) as env:
            if config is None:
                result = subprocess.run([str(binary), "-c", str(env.directory / "missing.toml")],
                                        capture_output=True, timeout=5)
                code = result.returncode
                assert code == 1, (config, code, result)
            else:
                config_text = {
                    "invalid TOML": "[",
                    "both disabled": env.config(logging=False, metrics=False),
                }[config]
                env.start_ingestor(binary, config_text)
                code = env.ingestor.wait(timeout=5)
                if config == "invalid TOML":
                    assert code != 0, (config, code)
                else:
                    assert code == 69, (config, code)
            assert not env.http.capture()
            statuses.append([config, code])
    return statuses


def startup_logs(binary, redis_binary):
    with isolated(redis_binary) as env:
        env.start_ingestor(binary, env.config(metrics=False))
        time.sleep(0.45)
        assert env.ingestor.poll() is None, "logging exited while Redis was unavailable"
        env.start_redis()
        env.entries(log("Redis appeared after startup"))
        until(lambda: env.rows("/loki") and env.acked(), "late Redis log stream")
        return log_rows(env)


def watchdog(binary, redis_binary):
    with isolated(redis_binary) as env:
        env.start_redis()
        key = "user/services/status/DeviceServer"
        good = status("DeviceServer", "RUNNING")
        bad = msgpack.unpackb(good)
        del bad["__bec_codec__"]["data"]["info"]["__bec_codec__"]["data"]["versions"]
        env.client.set(key, msgpack.packb(bad))
        env.client.set("metric:override", dynamic({"-override": 33}))
        launched = now_ms()
        env.start_ingestor(binary, env.config(logging=False, extra="""
[metrics.dynamic]
cpu_usage_pc = { read_type = { Poll = { Secondly = 30 } }, key = "metric:override" }
"""))
        until(lambda: len(env.named("service_statuses")) >= 30 and env.named("cpu_usage_pc-override"),
              "initial collectors")
        time.sleep(0.15)
        assert not env.named("deployment") and not env.named("cpu_usage_pc")
        env.client.set(key, good)
        until(lambda: env.named("deployment"), "watchdog restart")
        _, received = env.named("deployment")[0]
        assert 650 <= received - launched <= 4000, (received, launched)
        return [sample for sample in metric_rows(env) if sample[0]["__name__"]
                in {"deployment", "cpu_usage_pc-override"}]


def recovery(binary, redis_binary):
    def policy(request, _ordinal):
        return 204, "", 0.075 if request.path == "/loki" else 0

    with isolated(redis_binary, policy) as env:
        env.start_redis()
        count = 320
        env.entries(*(log(f"stress-{number:04d}") for number in range(count)))
        env.client.set("metric:recover", dynamic({"-before": 1}))
        env.start_ingestor(binary, env.config(extra="""
[metrics.dynamic]
recover = { read_type = { Poll = { Millis = 60 } }, key = "metric:recover" }
recover_pubsub = { read_type = "PubSub", key = "metric:recover-pubsub" }
"""))
        until(lambda: len(env.rows("/loki")) >= count and env.acked(), "all high-frequency logs",
              timeout=15)
        until(lambda: env.named("recover-before"), "initial polling")
        until(lambda: env.client.pubsub_numsub("metric:recover-pubsub")[0][1] == 1,
              "initial Pub/Sub subscription")
        env.stop(env.redis_process)
        time.sleep(0.4)
        env.start_redis()
        env.entries(log("after reconnect"))
        env.client.set("metric:recover", dynamic({"-after": 2}))
        until(lambda: env.named("recover-after"), "polling reconnect")
        until(lambda: env.client.pubsub_numsub("metric:recover-pubsub")[0][1] == 1,
              "Pub/Sub reconnect", timeout=12)
        env.client.publish("metric:recover-pubsub", dynamic({"-after": 3}))
        until(lambda: env.named("recover_pubsub-after"), "reconnected Pub/Sub sample")
        until(lambda: len(env.rows("/loki")) == count + 1 and env.acked(),
              "reconnected log stream", timeout=12)
        logs = log_rows(env)
        expected = [f"stress-{n:04d}" for n in range(count)] + ["after reconnect"]
        assert [row[2] for row in logs] == expected, "log ordering, loss or duplication"
        return logs


def shutdown(binary, redis_binary):
    def policy(request, _ordinal):
        return 204, "", 3 if request.path == "/loki" else 0

    with isolated(redis_binary, policy) as env:
        env.start_redis()
        env.entries(log("in flight"), log("also in flight"))
        env.start_ingestor(binary, env.config(metrics=False))
        until(lambda: len(env.rows("/loki")) == 2, "in-flight log push")
        assert env.pending() == 2
        env.ingestor.send_signal(signal.SIGTERM)
        code = env.ingestor.wait(timeout=6)
        assert code in (-signal.SIGTERM, 0, 128 + signal.SIGTERM), code
        # Rust exits immediately with both records pending. A graceful drain is
        # operationally meaningful, so record pending count and require explicit parity.
        return {"pending_after_SIGTERM": env.pending(), "logs": log_rows(env)}


def mimir_retry(binary, redis_binary):
    captured = []

    def policy(request, _ordinal):
        if not any(labels["__name__"] == "seq-counter" for labels, *_ in request.rows):
            return succeed(request, _ordinal)
        captured.append(request)
        if len(captured) == 1:
            return 400, "sample timestamp too old", 0
        if len(captured) == 2:
            return 502, "generic downstream failure", 0
        return succeed(request, _ordinal)

    with isolated(redis_binary, policy) as env:
        env.start_redis()
        env.start_ingestor(binary, env.config(logging=False, extra="""
[metrics.dynamic]
seq = { read_type = "PubSub", key = "metric:sequence" }
"""))
        until(lambda: env.client.pubsub_numsub("metric:sequence")[0][1] == 1, "Pub/Sub subscription")
        env.client.publish("metric:sequence", dynamic({"-counter": 123}))
        until(lambda: len(captured) >= 3, "Mimir remediated retry")
        assert captured[2].received - captured[1].received >= 4900, captured
        sample_rows = [[row for row in request.rows if row[0]["__name__"] == "seq-counter"]
                       for request in captured]
        first, second, third = sample_rows
        assert first[0][2] == 1700000000125, first
        assert second == third, (second, third)
        assert captured[1].received - 2000 <= second[0][2] <= captured[1].received + 100, second
        return [first, [(second[0][0], second[0][1], "rescue wall clock")]]


def backpressure(binary, redis_binary):
    def policy(request, ordinal):
        return 204, "", 3 if ordinal == 1 else 0

    with isolated(redis_binary, policy) as env:
        env.start_redis()
        env.start_ingestor(binary, env.config(logging=False, extra="""
[metrics.dynamic]
burst = { read_type = "PubSub", key = "metric:burst" }
"""))
        until(lambda: env.client.pubsub_numsub("metric:burst")[0][1] == 1, "Pub/Sub subscription")
        until(lambda: env.requests("/mimir"), "blocked write")
        total = 8192
        with env.client.pipeline(transaction=False) as pipe:
            for number in range(total):
                pipe.publish("metric:burst", dynamic({"-value": number}))
            pipe.execute()
        until(lambda: len(env.named("burst-value")) >= total, "metrics backlog recovery", timeout=20)
        rows = env.named("burst-value")
        assert [int(row[1]) for row, _ in rows] == list(range(total)), "loss, duplication or reorder"
        return [rows[0][0], rows[-1][0], len(rows)]


def pubsub_snapshot(binary, redis_binary):
    with isolated(redis_binary) as env:
        env.start_redis()
        env.client.set("metric:repo", dynamic({"_dirty": True, "_state": {
            "value": "dirty", "possible_values": ["clean", "dirty"],
        }}))
        env.client.set("metric:malformed", b"\xc1")
        env.start_ingestor(binary, env.config(logging=False, extra="""
[metrics.dynamic]
repo = { read_type = "PubSub", key = "metric:repo" }
account = { read_type = "PubSub", key = "metric:account" }
malformed = { read_type = "PubSub", key = "metric:malformed" }
"""))
        until(lambda: len(env.named("repo_state")) == 2 and env.named("repo_dirty"),
              "stored Pub/Sub snapshot")
        for channel in ("metric:repo", "metric:account", "metric:malformed"):
            until(lambda: env.client.pubsub_numsub(channel)[0][1] == 1, "live subscription")
        env.client.publish("metric:repo", dynamic({"_dirty": False}, timestamp=1700000001))
        env.client.publish("metric:account", dynamic({"_current": 12345}))
        env.client.publish("metric:malformed", dynamic({"_recovered": True}))
        names = {"repo_state", "repo_dirty", "account_current", "malformed_recovered"}
        until(lambda: len(env.named("repo_dirty")) == 2 and env.named("account_current")
              and env.named("malformed_recovered"), "live samples after snapshot")
        rows = [row for row, _ in env.rows("/mimir") if row[0]["__name__"] in names]
        dirty = [row[1:] for row in rows if row[0]["__name__"] == "repo_dirty"]
        assert dirty == [(1.0, 1700000000125), (0.0, 1700000001000)], dirty
        assert all(row[0]["__submetric_name__"] == "repo_state"
                   for row in rows if row[0]["__name__"] == "repo_state"), rows
        return sorted(rows, key=canonical)


def go_reliability(binary, redis_binary):
    with isolated(redis_binary) as env:
        env.start_ingestor(binary, env.config(logging=False))
        until(lambda: "Metrics Redis startup failed" in env.log(), "metrics-only initial Redis failure")
        env.start_redis()
        until(lambda: env.named("cpu_usage_pc"), "metrics-only startup recovery")
    with isolated(redis_binary) as env:
        env.start_ingestor(binary, env.config())
        until(lambda: "Metrics Redis startup failed" in env.log(), "initial Redis failure")
        env.start_redis()
        env.entries(log("recovered logging"))
        until(lambda: env.rows("/loki") and env.named("cpu_usage_pc"), "both services recovered")

    def delayed(request, _ordinal):
        return 204, "", 1.5 if request.path == "/loki" else 0

    with isolated(redis_binary, delayed) as env:
        env.start_redis()
        env.client.xadd("info/log", {"data": log("original stream")}, id="1-0")
        env.start_ingestor(binary, env.config(metrics=False))
        until(lambda: env.rows("/loki"), "original stream delivered")
        env.client.xadd("user/log", {"data": log("other stream")}, id="1-0")
        env.client.xgroup_create("user/log", "oracle", "0")
        env.client.xreadgroup("oracle", "reader", {"user/log": ">"})
        env.client.set("info/log", "temporarily wrong type")
        time.sleep(2)
        assert env.client.xpending("user/log", "oracle")["pending"] == 1
        assert len(env.rows("/loki")) == 1
        # Restore the original stream so its ACK retry can complete.
        env.client.delete("info/log")
        env.client.xadd("info/log", {"data": log("original stream")}, id="1-0")
        env.client.xgroup_create("info/log", "oracle", "0")
        env.client.xreadgroup("oracle", "reader", {"info/log": ">"})
        until(lambda: env.client.xpending("info/log", "oracle")["pending"] == 0,
              "original stream ACK")
        assert env.client.xpending("user/log", "oracle")["pending"] == 1
    return "passed"


def tls(binary, redis_binary):
    with isolated(redis_binary, tls=True) as env:
        env.start_redis()
        env.entries(log("authenticated TLS"))
        env.start_ingestor(binary, env.config(extra="""
[metrics.dynamic]
secure = { read_type = "PubSub", key = "metric:secure" }
"""))
        until(lambda: env.client.pubsub_numsub("metric:secure")[0][1] == 1, "TLS subscription")
        env.client.publish("metric:secure", dynamic({"-connected": True}))
        until(lambda: env.rows("/loki") and env.acked(), "TLS Loki request and Redis ACK")
        until(lambda: env.named("secure-connected"), "TLS Mimir request")
        return {"logs": log_rows(env), "metrics": [row for row, _ in env.named("secure-connected")]}


def timeout(binary, redis_binary):
    def policy(request, ordinal):
        return 204, "", 32 if ordinal == 1 else 0

    with isolated(redis_binary, policy) as env:
        env.start_redis()
        env.entries(log("slow downstream timed out"))
        env.start_ingestor(binary, env.config(metrics=False))
        until(lambda: len(env.requests("/loki")) >= 2 and env.acked(),
              "retry after HTTP deadline", timeout=43)
        first, second = env.requests("/loki")
        elapsed = second.received - first.received
        assert 34_500 <= elapsed <= 39_000, elapsed
        rows = log_rows(env)
        assert rows[0] == rows[1], rows
        return rows


DEFAULT_SCENARIOS = (semantic, positional, invalid_codec, pending, failure, response_body, retry, startup, startup_logs, watchdog, recovery,
                     shutdown, mimir_retry, backpressure)
SCENARIOS = {fn.__name__: fn for fn in (*DEFAULT_SCENARIOS, timeout, tls, pubsub_snapshot, go_reliability)}


def canonical(value):
    return json.dumps(value, sort_keys=True, ensure_ascii=False)


def main():
    global SNAPPY
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--rust", type=pathlib.Path,
                        help=f"binary built from Rust reference {REFERENCE}")
    parser.add_argument("--candidate", type=pathlib.Path,
                        help="Go executable, alone or for comparison against Rust")
    parser.add_argument("--redis-server", default="redis-server")
    parser.add_argument("--scenario", action="append", choices=SCENARIOS)
    args = parser.parse_args()
    SNAPPY = Snappy()
    redis_binary = shutil.which(args.redis_server)
    if redis_binary is None:
        parser.error(f"Redis executable not found: {args.redis_server}")
    binaries = [(label, path.resolve()) for label, path in
                (("Rust", args.rust), ("Candidate", args.candidate)) if path is not None]
    if not binaries:
        parser.error("provide --rust, --candidate, or both")
    for _, binary in binaries:
        if not os.access(binary, os.X_OK):
            parser.error(f"executable not found: {binary}")
    different = []
    for name in args.scenario or [fn.__name__ for fn in DEFAULT_SCENARIOS]:
        case = SCENARIOS[name]
        results = []
        for label, binary in binaries:
            print(f"{name}: {label}", flush=True)
            results.append(case(binary, redis_binary))
        if len(results) == 1:
            continue
        expected, observed = results
        a, b = (json.dumps(value, indent=2, sort_keys=True).splitlines()
                for value in (expected, observed))
        if a != b:
            different.append(name)
            print("\n".join(difflib.unified_diff(a, b, "Rust", "Candidate")))
    if different:
        parser.exit(1, f"Behavioural differences: {', '.join(different)}\n")
    print("All requested scenarios passed")


if __name__ == "__main__":
    main()
