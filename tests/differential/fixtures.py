"""BEC MessagePack fixtures shaped like the pinned Python serializer."""

import msgpack


def envelope(encoder, kind, data):
    return {"__bec_codec__": {"encoder_name": encoder, "type_name": kind, "data": data}}


def packed(encoder, kind, data):
    return msgpack.packb(envelope(encoder, kind, data), use_bin_type=True)


def log(text, *, timestamp=1700000000.125, exception=None, service="DeviceServer",
        level="INFO", line=42, unexpected=False, missing=None):
    record = {
        "elapsed": {"repr": "0:00:00", "seconds": 0.5},
        "exception": exception,
        "extra": {"mixed": [True, {"key": 3}]},
        "file": {"name": "instrument.py", "path": "/opt/bec/instrument.py"},
        "function": "update", "level": {"icon": "", "name": level, "no": 20},
        "line": line, "message": text, "module": "instrument", "name": "instrument",
        "process": {"name": "MainProcess", "id": 123},
        "thread": {"name": "Worker", "id": 456},
        "time": {"repr": "", "timestamp": timestamp},
    }
    if unexpected:
        record["unexpected"] = {"new": "field"}
    if missing:
        del record[missing]
    return packed(
        "BECMessage", "LogMessage",
        {"metadata": {}, "log_type": "info", "log_msg": {
            "record": record, "service_name": service, "text": text,
        }},
    )


def dynamic(values, timestamp=1700000000.125):
    metrics = {}
    for name, value in values.items():
        if isinstance(value, dict):
            kind, data = "str", value
        else:
            kind, data = type(value).__name__, {"value": value}
        metrics[name] = envelope(
            "BaseModel", f"_{kind.capitalize()}DynamicMetricValue",
            {"type_name": kind, **data},
        )
    return packed(
        "BECMessage", "DynamicMetricMessage",
        {"metadata": {}, "metrics": metrics, "timestamp": timestamp},
    )


def status(service, value):
    return packed(
        "BECMessage", "StatusMessage",
        {"name": service, "metadata": {},
         "status": envelope("Enum", "BECStatus", value),
         "info": envelope("BaseModel", "ServiceInfo", {
             "user": "test", "hostname": "host", "timestamp": 1700000000.0,
             "versions": {name: "1.2.3" for name in (
                 "bec_lib", "bec_server", "bec_ipython_client", "bec_widgets", "ophyd_devices"
             )},
         })},
    )
