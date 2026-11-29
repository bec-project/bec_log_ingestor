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
	f.Add([]byte{0xc0})
	f.Add([]byte{0x81, 0xa1, 'a', 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = DecodeLog(data)
		_, _ = DecodeStatus(data)
		_, _ = DecodeMetrics(data)
	})
}
