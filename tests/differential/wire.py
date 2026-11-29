"""Decode the pinned Prometheus remote-write schema and Snappy block format."""

import ctypes
import ctypes.util
import struct


class Snappy:
    def __init__(self):
        name = ctypes.util.find_library("snappy")
        if name is None:
            raise RuntimeError("install the libsnappy runtime library")
        self.lib = ctypes.CDLL(name)
        self.lib.snappy_uncompressed_length.argtypes = [
            ctypes.c_char_p, ctypes.c_size_t, ctypes.POINTER(ctypes.c_size_t)
        ]
        self.lib.snappy_uncompress.argtypes = [
            ctypes.c_char_p, ctypes.c_size_t, ctypes.c_void_p,
            ctypes.POINTER(ctypes.c_size_t)
        ]

    def decode(self, body):
        size = ctypes.c_size_t()
        if self.lib.snappy_uncompressed_length(body, len(body), ctypes.byref(size)):
            raise ValueError("invalid Snappy block")
        if size.value > 64 * 1024 * 1024:
            raise ValueError("remote-write block exceeds capture limit")
        output = ctypes.create_string_buffer(size.value)
        if self.lib.snappy_uncompress(body, len(body), output, ctypes.byref(size)):
            raise ValueError("invalid Snappy block")
        return output.raw[:size.value]


def varint(data, offset):
    result = 0
    for shift in range(0, 70, 7):
        if offset >= len(data):
            break
        byte = data[offset]
        offset += 1
        result |= (byte & 127) << shift
        if byte < 128 and result < 1 << 64:
            return result, offset
    raise ValueError("truncated or invalid protobuf varint")


def fields(data):
    offset = 0
    while offset < len(data):
        tag, offset = varint(data, offset)
        number, kind = tag >> 3, tag & 7
        if not number:
            raise ValueError("zero protobuf field number")
        if kind == 0:
            value, offset = varint(data, offset)
        elif kind in (1, 2, 5):
            if kind == 2:
                length, offset = varint(data, offset)
            else:
                length = 8 if kind == 1 else 4
            end = offset + length
            if end > len(data):
                raise ValueError("truncated protobuf field")
            value, offset = data[offset:end], end
        else:
            raise ValueError(f"unexpected protobuf wire type {kind}")
        yield number, kind, value


def remote_write(data):
    for field, kind, series in fields(data):
        if (field, kind) != (1, 2):
            raise ValueError("unexpected WriteRequest field")
        labels, samples = [], []
        for field, kind, payload in fields(series):
            if kind != 2:
                raise ValueError("invalid TimeSeries wire type")
            contents = {(field, kind): value for field, kind, value in fields(payload)}
            if field == 1:
                if contents.keys() - {(1, 2), (2, 2)}:
                    raise ValueError("unexpected Label field")
                labels.append((
                    contents.get((1, 2), b"").decode(),
                    contents.get((2, 2), b"").decode()
                ))
            elif field == 2:
                if contents.keys() - {(1, 1), (2, 0)}:
                    raise ValueError("unexpected Sample field")
                value = struct.unpack("<d", contents.get((1, 1), b"\0" * 8))[0]
                timestamp = contents.get((2, 0), 0)
                if timestamp >= 1 << 63:
                    timestamp -= 1 << 64
                samples.append((value, timestamp))
            else:
                raise ValueError("unexpected TimeSeries field")
        if len(labels) != len(dict(labels)):
            raise ValueError("duplicate remote-write label name")
        for value, timestamp in samples:
            yield dict(labels), value, timestamp
