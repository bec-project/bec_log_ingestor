// Package beccodec decodes the MessagePack models consumed by BEC ingestion.
package beccodec

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"unicode/utf8"

	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
)

type object = map[string]any

type Log struct {
	Service, Level, Message, FileName, FilePath, Function, Module string
	Line, ProcessID                                               uint64
	Timestamp                                                     float64
	Exception                                                     any
}

type Status struct {
	State       string
	Versions    map[string]string
	ServiceInfo bool
}

type Metric struct {
	Suffix   string
	Number   float64
	Text     *string
	Possible []string
}

type Metrics struct {
	Timestamp *float64
	Values    []Metric
}

func decode(data []byte) (object, error) {
	input := bytes.NewReader(data)
	decoder := msgpack.NewDecoder(input)
	v, err := decodeValue(decoder, input, 0)
	if err != nil {
		return nil, err
	}
	return envelope(v)
}

// Limit nesting and check container lengths before allocating. A MessagePack
// element needs at least one byte, and each map entry needs at least two.
func decodeValue(d *msgpack.Decoder, input *bytes.Reader, depth int) (any, error) {
	if depth >= 128 {
		return nil, fmt.Errorf("MessagePack nesting limit exceeded")
	}
	code, err := d.PeekCode()
	if err != nil {
		return nil, err
	}
	switch {
	case msgpcode.IsFixedMap(code) || code == msgpcode.Map16 || code == msgpcode.Map32:
		n, err := d.DecodeMapLen()
		if err != nil {
			return nil, err
		}
		if n < 0 || n > input.Len()/2 {
			return nil, fmt.Errorf("invalid MessagePack map length")
		}
		result := make(object, n)
		for range n {
			key, err := decodeValue(d, input, depth+1)
			if err != nil {
				return nil, err
			}
			name, ok := key.(string)
			if !ok || !utf8.ValidString(name) {
				return nil, fmt.Errorf("invalid MessagePack map key")
			}
			value, err := decodeValue(d, input, depth+1)
			if err != nil {
				return nil, err
			}
			result[name] = value
		}
		return result, nil
	case msgpcode.IsFixedArray(code) || code == msgpcode.Array16 || code == msgpcode.Array32:
		n, err := d.DecodeArrayLen()
		if err != nil {
			return nil, err
		}
		if n < 0 || n > input.Len() {
			return nil, fmt.Errorf("invalid MessagePack array length")
		}
		result := make([]any, n)
		for i := range result {
			result[i], err = decodeValue(d, input, depth+1)
			if err != nil {
				return nil, err
			}
		}
		return result, nil
	default:
		if err := checkScalarLength(input, code); err != nil {
			return nil, err
		}
		return d.DecodeInterface()
	}
}

func envelope(v any) (object, error) {
	top, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected BEC envelope")
	}
	codec, ok := top["__bec_codec__"].(map[string]any)
	if !ok || !validFields(codec, "s", "encoder_name", "type_name") {
		return nil, fmt.Errorf("invalid BEC codec metadata")
	}
	data, ok := codec["data"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected BEC payload map")
	}
	return data, nil
}

func validFields(o object, kind string, keys ...string) bool {
	for _, key := range keys {
		value, exists := o[key]
		if !exists {
			return false
		}
		switch kind {
		case "s":
			s, ok := value.(string)
			if !ok || !utf8.ValidString(s) {
				return false
			}
		case "n":
			if _, ok := number(value); !ok {
				return false
			}
		case "json":
			if !jsonValue(value) {
				return false
			}
		case "u":
			if _, ok := unsigned(value); !ok {
				return false
			}
		}
	}
	return true
}

func unsigned(v any) (uint64, bool) {
	switch v := v.(type) {
	case uint8:
		return uint64(v), true
	case uint16:
		return uint64(v), true
	case uint32:
		return uint64(v), true
	case uint64:
		return v, true
	case int8:
		return uint64(v), v >= 0
	case int16:
		return uint64(v), v >= 0
	case int32:
		return uint64(v), v >= 0
	case int64:
		return uint64(v), v >= 0
	default:
		return 0, false
	}
}

func number(v any) (float64, bool) {
	switch v := v.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int8:
		return float64(v), true
	case int16:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	}
	u, ok := unsigned(v)
	return float64(u), ok
}

func DecodeLog(data []byte) (Log, error) {
	payload, err := decode(data)
	if err != nil {
		return Log{}, err
	}
	message, _ := payload["log_msg"].(object)
	record, _ := message["record"].(object)
	elapsed, _ := record["elapsed"].(object)
	level, _ := record["level"].(object)
	file, _ := record["file"].(object)
	process, _ := record["process"].(object)
	thread, _ := record["thread"].(object)
	ts, _ := record["time"].(object)
	if !validFields(payload, "s", "log_type") || !validFields(payload, "json", "metadata") ||
		!validFields(message, "s", "service_name", "text") ||
		!validFields(record, "s", "function", "message", "module", "name") ||
		!validFields(record, "u", "line") || !validFields(record, "json", "extra") || !jsonValue(record["exception"]) ||
		!validFields(elapsed, "s", "repr") || !validFields(elapsed, "n", "seconds") ||
		!validFields(level, "s", "icon", "name") || !validFields(level, "u", "no") ||
		!validFields(file, "s", "name", "path") ||
		!validFields(process, "s", "name") || !validFields(process, "u", "id") ||
		!validFields(thread, "s", "name") || !validFields(thread, "u", "id") ||
		!validFields(ts, "s", "repr") || !validFields(ts, "n", "timestamp") {
		return Log{}, fmt.Errorf("missing or invalid log fields")
	}
	line, _ := unsigned(record["line"])
	pid, _ := unsigned(process["id"])
	timestamp, _ := number(ts["timestamp"])
	return Log{
		Service: message["service_name"].(string), Level: level["name"].(string),
		Message: record["message"].(string), FileName: file["name"].(string), FilePath: file["path"].(string),
		Function: record["function"].(string), Module: record["module"].(string), Line: line,
		ProcessID: pid, Timestamp: timestamp, Exception: record["exception"],
	}, nil
}

func DecodeStatus(data []byte) (Status, error) {
	payload, err := decode(data)
	if err != nil {
		return Status{}, err
	}
	codec, _ := payload["status"].(object)
	inner, _ := codec["__bec_codec__"].(object)
	info, validInfo := payload["info"].(object)
	if !validFields(payload, "s", "name") || !validInfo || !jsonValue(info) || !validMetadata(payload) || !validFields(inner, "s", "encoder_name", "type_name") {
		return Status{}, fmt.Errorf("invalid service status")
	}
	var result Status
	states := [...]string{"RUNNING", "BUSY", "IDLE", "ERROR"}
	if i, ok := unsigned(inner["data"]); ok && i < uint64(len(states)) {
		result.State = states[i]
	} else {
		for _, state := range states {
			if inner["data"] == state || unitVariant(inner["data"], state) {
				result.State = state
			}
		}
	}
	if result.State == "" {
		return Status{}, fmt.Errorf("invalid status variant")
	}
	service, err := envelope(info)
	if err != nil || !validFields(service, "s", "hostname", "user") {
		return result, nil
	}
	if service["timestamp"] != nil && !validFields(service, "n", "timestamp") {
		return result, nil
	}
	result.ServiceInfo = true
	if service["versions"] == nil {
		return result, nil
	}
	versions, _ := service["versions"].(object)
	fields := []string{"bec_lib", "bec_ipython_client", "bec_server", "bec_widgets", "ophyd_devices"}
	if !validFields(versions, "s", fields...) {
		result.ServiceInfo = false
		return result, nil
	}
	result.Versions = make(map[string]string, len(fields))
	for _, field := range fields {
		result.Versions[field] = versions[field].(string)
	}
	return result, nil
}

func DecodeMetrics(data []byte) (Metrics, error) {
	payload, err := decode(data)
	if err != nil {
		return Metrics{}, err
	}
	values, ok := payload["metrics"].(object)
	if !ok || !validMetadata(payload) {
		return Metrics{}, fmt.Errorf("invalid metrics map")
	}
	result := Metrics{Values: make([]Metric, 0, len(values))}
	if v := payload["timestamp"]; v != nil {
		ts, ok := number(v)
		if !ok {
			return Metrics{}, fmt.Errorf("invalid metrics timestamp")
		}
		result.Timestamp = &ts
	}
	for key, value := range values {
		inner, err := envelope(value)
		if err != nil {
			return Metrics{}, err
		}
		if typ, exists := inner["type_name"]; exists {
			if _, ok := typ.(string); !ok {
				return Metrics{}, fmt.Errorf("invalid metric type name")
			}
		}
		metric := Metric{Suffix: key}
		switch v := inner["value"].(type) {
		case string:
			metric.Text = &v
			if raw := inner["possible_values"]; raw != nil {
				items, ok := raw.([]any)
				if !ok {
					return Metrics{}, fmt.Errorf("invalid possible values")
				}
				metric.Possible = make([]string, 0, len(items))
				for _, item := range items {
					s, ok := item.(string)
					if !ok {
						return Metrics{}, fmt.Errorf("invalid possible value")
					}
					metric.Possible = append(metric.Possible, s)
				}
			}
		case bool:
			if v {
				metric.Number = 1
			}
		default:
			var ok bool
			if metric.Number, ok = number(v); !ok {
				return Metrics{}, fmt.Errorf("invalid metric value")
			}
		}
		result.Values = append(result.Values, metric)
	}
	return result, nil
}

func jsonValue(value any) bool {
	switch v := value.(type) {
	case nil, bool:
		return true
	case string:
		return utf8.ValidString(v)
	case map[string]any:
		for _, item := range v {
			if !jsonValue(item) {
				return false
			}
		}
		return true
	case []any:
		for _, item := range v {
			if !jsonValue(item) {
				return false
			}
		}
		return true
	default:
		n, ok := number(v)
		return ok && !math.IsInf(n, 0) && !math.IsNaN(n)
	}
}

func validMetadata(payload object) bool {
	if value, exists := payload["metadata"]; exists {
		_, ok := value.(object)
		return ok && jsonValue(value)
	}
	return true
}

func unitVariant(value any, state string) bool {
	m, ok := value.(object)
	if !ok || len(m) != 1 {
		return false
	}
	payload, exists := m[state]
	return exists && payload == nil
}

// Verify that byte strings and extension payloads fit before allowing the
// MessagePack decoder to allocate according to the prefix.
func checkScalarLength(input *bytes.Reader, code byte) error {
	var width, extra int
	switch code {
	case msgpcode.Bin8, msgpcode.Str8, msgpcode.Ext8:
		width = 1
	case msgpcode.Bin16, msgpcode.Str16, msgpcode.Ext16:
		width = 2
	case msgpcode.Bin32, msgpcode.Str32, msgpcode.Ext32:
		width = 4
	default:
		return nil
	}
	if code == msgpcode.Ext8 || code == msgpcode.Ext16 || code == msgpcode.Ext32 {
		extra = 1
	}
	var header [4]byte
	remaining := input.Len() - 1 - width - extra
	offset := input.Size() - int64(input.Len()) + 1
	if remaining < 0 {
		return fmt.Errorf("truncated MessagePack scalar header")
	}
	if _, err := input.ReadAt(header[4-width:], offset); err != nil {
		return err
	}
	if uint64(binary.BigEndian.Uint32(header[:])) > uint64(remaining) {
		return fmt.Errorf("truncated MessagePack scalar payload")
	}
	return nil
}
