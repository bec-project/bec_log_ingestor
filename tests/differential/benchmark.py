#!/usr/bin/env python3
"""Measure log and metric ingestion in isolated, matched Linux workloads."""

import argparse
import hashlib
import json
import math
import os
import pathlib
import platform
import shutil
import statistics
import sys
import threading
import time

import run
from fixtures import dynamic, log, status
from wire import Snappy


SCENARIOS = {
    "idle": (0, 0),
    "normal": (500, 0),
    "peak": (4000, 0),
    "overload": (12000, 0),
    "backpressure": (2500, 0.100),
}
EXTRA = """
[metrics.dynamic]
benchmark = { read_type = "PubSub", key = "bench:metrics" }
"""


def proc_sample(pid):
    path = pathlib.Path("/proc") / str(pid)
    stat = (path / "stat").read_text().rsplit(") ", 1)[1].split()
    cpu = (int(stat[11]) + int(stat[12])) / os.sysconf("SC_CLK_TCK")
    status_fields = dict(line.split(":", 1) for line in (path / "status").read_text().splitlines())
    return {
        "cpu_seconds": cpu,
        "rss_kib": int(status_fields["VmRSS"].split()[0]),
        "peak_rss_kib": int(status_fields["VmHWM"].split()[0]),
        "at": time.monotonic(),
    }


def latency_summary(values):
    if not values:
        return None
    values = sorted(values)
    return {f"p{percentile}_ms": round(values[math.ceil(len(values)*percentile/100)-1], 3)
            for percentile in (50, 95, 99)}


class Capture:
    def __init__(self, delay):
        self.delay = delay
        self.first = None
        self.recovered = None
        self.log_latency = []
        self.metric_latency = []
        self.log_received = []
        self.log_ids = set()
        self.lock = threading.Lock()

    def __call__(self, request, _ordinal):
        with self.lock:
            self.first = self.first or request.received
            if request.path == "/loki":
                for _, timestamp, text, _ in request.rows:
                    if text == "recovery probe":
                        self.recovered = request.received
                    elif text.startswith("benchmark "):
                        self.log_latency.append(request.received - int(timestamp)/1_000_000)
                        self.log_received.append(request.received)
                        self.log_ids.add(text.split(" ", 2)[1])
            else:
                for labels, _, timestamp in request.rows:
                    if labels["__name__"] == "benchmark-throughput":
                        self.metric_latency.append(request.received - timestamp)
        return 204, "", self.delay if request.path == "/loki" else 0

    def count(self):
        with self.lock:
            return len(self.log_latency), len(self.metric_latency)


def start(env, binary):
    env.start_redis()
    # Leave an empty stream to permit immediate consumer group creation.
    stream = "user/log"
    empty_id = env.client.xadd(stream, {"seed": "benchmark"})
    env.client.xdel(stream, empty_id)
    for service, value in zip(run.SERVICE_NAMES, (0, 2, -1, "ERROR", 1)):
        env.client.set(f"user/services/status/{service}", status(service, value))
    cfg = env.config(chunks=100, extra=EXTRA).replace(
        "push_interval = { Millis = 25 }", "push_interval = { Millis = 1 }"
    )
    started = run.now_ms()
    env.start_ingestor(binary, cfg)
    run.until(lambda: env.client.pubsub_numsub("bench:metrics")[0][1] == 1,
              "benchmark Pub/Sub subscription")
    return started


def offer(env, rate, duration):
    offered = 0
    metrics = 0
    first = time.monotonic()
    # Offer at most 20 ms of messages per pipeline to bound publisher burst size.
    pace = 0.020
    total = int(rate * duration)
    if not rate:
        time.sleep(duration)
        return 0, 0, time.monotonic() - first
    for offset in range(0, total, max(1, int(rate * pace))):
        time.sleep(max(0, first + offset / rate - time.monotonic()))
        timestamp = time.time_ns() / 1_000_000_000
        with env.client.pipeline(transaction=False) as pipe:
            count = min(max(1, int(rate * pace)), total - offset)
            for number in range(offset, offset + count):
                level = "ERROR" if number % 20 == 0 else "INFO"
                exc = {"type": "RuntimeError", "value": "temperature read timeout"} if level == "ERROR" else None
                text = f"benchmark {number:08d} DeviceServer update, signal sample received"
                pipe.xadd("user/log", {"data": log(text, timestamp=timestamp, level=level,
                                                    exception=exc)})
            pipe.publish("bench:metrics", dynamic({
                "-throughput": metrics,
                "-mode": {"value": "busy", "possible_values": ["idle", "busy", "error"]},
                "-running": True,
            }, timestamp))
            pipe.execute()
        offered += count
        metrics += 1
    time.sleep(max(0, first + duration - time.monotonic()))
    return offered, metrics, time.monotonic() - first


def benchmark(binary, redis_binary, scenario, duration, drain_timeout):
    rate, delay = SCENARIOS[scenario]
    capture = Capture(delay)
    with run.isolated(redis_binary, capture, retain_requests=False) as env:
        launched = start(env, binary)
        pid = env.ingestor.pid
        ready = run.until(lambda: capture.first, "first downstream request")
        baseline = proc_sample(pid)
        samples = []
        stop = threading.Event()

        def monitor():
            while not stop.wait(0.1):
                samples.append(proc_sample(pid))

        sampler = threading.Thread(target=monitor)
        sampler.start()
        try:
            window_start = run.now_ms()
            offered, metrics, elapsed = offer(env, rate, duration)
            window_end = run.now_ms()
        finally:
            stop.set()
            sampler.join()
        active_end = proc_sample(pid)
        try:
            run.until(lambda: capture.count() == (offered, metrics) and env.acked(),
                      "complete benchmark drain", timeout=drain_timeout)
            drained = True
        except AssertionError:
            drained = False
        drain_end = run.now_ms()
        final = proc_sample(pid)
        env.http.capture()  # Raise any decode errors.
        logs_received, metrics_received = capture.count()
        window_count = sum(window_start <= at <= window_end for at in capture.log_received)
        rss = [sample["rss_kib"] for sample in samples] or [active_end["rss_kib"]]
        quartiles = [rss[i*len(rss)//4:(i+1)*len(rss)//4] for i in range(4)]
        return {
            "target_logs_per_s": rate,
            "simulated_loki_delay_ms": delay * 1000,
            "duration_seconds": round(elapsed, 3),
            "startup_ms": ready - launched,
            "logs_offered": offered,
            "logs_received": logs_received,
            "unique_logs_received": len(capture.log_ids),
            "dynamic_events_offered": metrics,
            "dynamic_events_received": metrics_received,
            "offered_logs_per_s": round(offered / elapsed, 1),
            "received_logs_per_s_during_offer": round(window_count / elapsed, 1),
            "cpu_percent_of_one_core_during_offer": round(
                (active_end["cpu_seconds"] - baseline["cpu_seconds"]) * 100 /
                (active_end["at"] - baseline["at"]), 2),
            "startup_rss_kib": baseline["rss_kib"],
            "median_rss_kib_during_offer": statistics.median(rss),
            "median_rss_kib_by_time_quartile": [statistics.median(group) if group else None
                                                for group in quartiles],
            "end_rss_kib": active_end["rss_kib"],
            "peak_rss_kib": final["peak_rss_kib"],
            "drained": drained,
            "drain_ms": drain_end - window_end,
            "log_latency": latency_summary(capture.log_latency),
            "dynamic_event_latency": latency_summary(capture.metric_latency),
        }


def recovery(binary, redis_binary):
    capture = Capture(0)
    with run.isolated(redis_binary, capture, retain_requests=False) as env:
        start(env, binary)
        run.until(lambda: capture.first, "initial downstream request")
        env.stop(env.redis_process)
        time.sleep(0.5)
        env.start_redis()
        started = run.now_ms()
        env.entries(log("recovery probe"))
        seen = run.until(lambda: capture.recovered, "log recovery", timeout=15)
        run.until(lambda: env.acked(), "log acknowledgement after recovery")
        run.until(lambda: env.client.pubsub_numsub("bench:metrics")[0][1] == 1,
                  "Pub/Sub recovery", timeout=15)
        return {"redis_outage_hold_ms": 500,
                "first_log_after_redis_ready_ms": seen - started,
                "pubsub_ready_after_redis_ready_ms": run.now_ms() - started}


def binary_info(path):
    with path.open("rb") as handle:
        return {"path": str(path), "bytes": path.stat().st_size,
                "sha256": hashlib.file_digest(handle, "sha256").hexdigest()}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--rust", required=True, type=pathlib.Path)
    parser.add_argument("--candidate", required=True, type=pathlib.Path)
    parser.add_argument("--duration", default=5, type=float)
    parser.add_argument("--drain-timeout", default=20, type=float)
    parser.add_argument("--repeat", default=1, type=int)
    parser.add_argument("--normal-rate", type=int, default=500, help="offered logs/second for normal")
    parser.add_argument("--redis-server", default="redis-server")
    parser.add_argument("--scenario", choices=[*SCENARIOS, "recovery"], action="append")
    parser.add_argument("--output", type=pathlib.Path)
    args = parser.parse_args()
    if platform.system() != "Linux" or not pathlib.Path("/proc/self/status").exists():
        parser.error("Linux procfs is required")
    if args.duration <= 0 or args.drain_timeout <= 0 or args.repeat <= 0:
        parser.error("duration, drain timeout and repetitions must be positive")
    if args.normal_rate <= 0:
        parser.error("--normal-rate must be positive")
    SCENARIOS["normal"] = (args.normal_rate, 0)
    executables = {"rust": args.rust.resolve(), "go": args.candidate.resolve()}
    redis_binary = shutil.which(args.redis_server)
    if redis_binary is None:
        parser.error(f"Redis executable not found: {args.redis_server}")
    for path in executables.values():
        if not os.access(path, os.X_OK):
            parser.error(f"executable not found: {path}")
    run.SNAPPY = Snappy()
    report = {
        "rust_reference": run.REFERENCE,
        "host": {"kernel": platform.release(), "arch": platform.machine(),
                 "visible_cpus": len(os.sched_getaffinity(0))},
        "measurement": {"redis_stream_chunk_size": 100, "loki_push_interval_ms": 1,
                        "mimir_push_interval_ms": 25, "offer_tick_ms": 20,
                        "drain_timeout_seconds": args.drain_timeout},
        "binaries": {name: binary_info(path) for name, path in executables.items()},
        "runs": [],
    }
    for repeat in range(args.repeat):
        ordered = list(executables.items())
        if repeat % 2:
            ordered.reverse()
        for scenario in args.scenario or [*SCENARIOS, "recovery"]:
            for name, path in ordered:
                print(f"run {repeat+1} {scenario} {name}", file=sys.stderr, flush=True)
                if scenario == "recovery":
                    result = recovery(path, redis_binary)
                else:
                    result = benchmark(path, redis_binary, scenario, args.duration, args.drain_timeout)
                report["runs"].append({"repeat": repeat+1, "scenario": scenario, "binary": name,
                                       **result})
    result = json.dumps(report, indent=2) + "\n"
    if args.output:
        args.output.write_text(result)
    else:
        print(result, end="")


if __name__ == "__main__":
    main()
