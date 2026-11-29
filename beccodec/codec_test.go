package beccodec

import (
	"math"
	"testing"

	"github.com/vmihailenco/msgpack/v5"
)

func wrapped(name string, value any) object {
	return object{"__bec_codec__": object{"encoder_name": "BECMessage", "type_name": name, "data": value}}
}

func TestMetricConversion(t *testing.T) {
	for _, tc := range []struct {
		name     string
		input    any
		expected float64
	}{
		{"integer", int64(math.MinInt64), float64(math.MinInt64)}, {"unsigned", uint64(math.MaxUint64), float64(uint64(math.MaxUint64))},
		{"true", true, 1}, {"false", false, 0}, {"float", -0.5, -0.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := msgpack.Marshal(wrapped("DynamicMetricMessage", object{"metrics": object{"-test": wrapped("ignored", object{"value": tc.input})}}))
			if err != nil {
				t.Fatal(err)
			}
			m, err := DecodeMetrics(data)
			if err != nil {
				t.Fatal(err)
			}
			if len(m.Values) != 1 || m.Values[0].Number != tc.expected || m.Values[0].Suffix != "-test" {
				t.Fatalf("unexpected decoded metrics %+v", m)
			}
		})
	}
}

func TestStatusUsesVariantIndex(t *testing.T) {
	for _, tc := range []struct {
		input    any
		expected string
	}{{2, "IDLE"}, {"RUNNING", "RUNNING"}, {-1, ""}, {[]int{1}, ""}} {
		data, err := msgpack.Marshal(wrapped("StatusMessage", object{"name": "test", "info": object{}, "status": wrapped("BECStatus", tc.input)}))
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeStatus(data)
		if got.State != tc.expected || (err != nil) != (tc.expected == "") {
			t.Errorf("%v: got %+v, %v", tc.input, got, err)
		}
	}
}

func FuzzDecode(f *testing.F) {
	f.Add(representativeLog(f))
	for _, seed := range []object{
		wrapped("DynamicMetricMessage", object{"metrics": object{
			"-level": wrapped("str", object{"value": "high", "possible_values": []string{"high", "low"}}),
			"-count": wrapped("int", object{"value": int64(123)}),
		}}),
		wrapped("StatusMessage", object{"name": "DeviceServer", "status": wrapped("BECStatus", 2), "info": object{}}),
	} {
		data, err := msgpack.Marshal(seed)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
	f.Add([]byte{0xc0})
	f.Add([]byte{0x81, 0xa1, 'a', 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = DecodeLog(data)
		_, _ = DecodeStatus(data)
		_, _ = DecodeMetrics(data)
	})
}

func representativeLog(t testing.TB) []byte {
	t.Helper()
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
		t.Fatal(err)
	}
	return data
}
