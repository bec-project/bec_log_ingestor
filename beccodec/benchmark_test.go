package beccodec

import (
	"testing"

	"github.com/vmihailenco/msgpack/v5"
)

func BenchmarkDecodeLog(b *testing.B) {
	data, err := msgpack.Marshal(wrapped("LogMessage", object{
		"log_type": "error", "metadata": object{},
		"log_msg": object{"service_name": "DeviceServer", "text": "Signal callback failed", "record": object{
			"elapsed":   object{"repr": "00:00:20", "seconds": 20.0},
			"exception": object{"type": "RuntimeError", "value": "Temperature read timed out"},
			"extra":     object{"device": "Temperature", "sample": 42.0},
			"file":      object{"name": "instrument.py", "path": "/opt/bec/instrument.py"},
			"function":  "update", "level": object{"icon": "", "name": "ERROR", "no": 40},
			"line": 42, "message": "Signal callback failed", "module": "instrument", "name": "instrument",
			"process": object{"name": "MainProcess", "id": 123},
			"thread":  object{"name": "Worker", "id": 456},
			"time":    object{"repr": "", "timestamp": 1700000000.125},
		}},
	}))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		if _, err := DecodeLog(data); err != nil {
			b.Fatal(err)
		}
	}
}
