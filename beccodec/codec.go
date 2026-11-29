// Package beccodec decodes the MessagePack models consumed by BEC ingestion.
package beccodec

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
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

func decode(data []byte) (any, error) {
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

// serde accepts the map and compact positional representations of structs.
func fields(v any, names ...string) object {
	switch v := v.(type) {
	case object:
		return v
	case []any:
		if len(v) > len(names) {
			return nil
		}
		result := make(object, len(v))
		for i, value := range v {
			result[names[i]] = value
		}
		return result
	default:
		return nil
	}
}

func envelope(v any) (any, error) {
	top := fields(v, "__bec_codec__")
	codec := fields(top["__bec_codec__"], "encoder_name", "type_name", "data")
	if !validFields(codec, textField, "encoder_name", "type_name") {
		return nil, fmt.Errorf("invalid BEC codec metadata")
	}
	return codec["data"], nil
}

type fieldType uint8

const (
	textField fieldType = iota
	numberField
	unsignedField
	jsonField
)

func validFields(o object, kind fieldType, keys ...string) bool {
	for _, key := range keys {
		value, exists := o[key]
		if !exists {
			return false
		}
		switch kind {
		case textField:
			s, ok := value.(string)
			if !ok || !utf8.ValidString(s) {
				return false
			}
		case numberField:
			if _, ok := number(value); !ok {
				return false
			}
		case jsonField:
			if !jsonValue(value) {
				return false
			}
		case unsignedField:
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
	value, err := decode(data)
	if err != nil {
		return Log{}, err
	}
	payload := fields(value, "log_type", "log_msg", "metadata")
	message := fields(payload["log_msg"], "record", "service_name", "text")
	record := fields(message["record"], "elapsed", "exception", "extra", "file", "function", "level",
		"line", "message", "module", "name", "process", "thread", "time")
	elapsed := fields(record["elapsed"], "repr", "seconds")
	level := fields(record["level"], "icon", "name", "no")
	file := fields(record["file"], "name", "path")
	process := fields(record["process"], "name", "id")
	thread := fields(record["thread"], "name", "id")
	ts := fields(record["time"], "repr", "timestamp")
	if !validFields(payload, textField, "log_type") || !validFields(payload, jsonField, "metadata") ||
		!validFields(message, textField, "service_name", "text") ||
		!validFields(record, textField, "function", "message", "module", "name") ||
		!validFields(record, unsignedField, "line") || !validFields(record, jsonField, "extra") || !jsonValue(record["exception"]) ||
		!validFields(elapsed, textField, "repr") || !validFields(elapsed, numberField, "seconds") ||
		!validFields(level, textField, "icon", "name") || !validFields(level, unsignedField, "no") ||
		!validFields(file, textField, "name", "path") ||
		!validFields(process, textField, "name") || !validFields(process, unsignedField, "id") ||
		!validFields(thread, textField, "name") || !validFields(thread, unsignedField, "id") ||
		!validFields(ts, textField, "repr") || !validFields(ts, numberField, "timestamp") {
		return Log{}, fmt.Errorf("missing or invalid log fields")
	}
	line, _ := unsigned(record["line"])
	pid, _ := unsigned(process["id"])
	timestamp, _ := number(ts["timestamp"])
	return Log{
		Service: message["service_name"].(string), Level: level["name"].(string),
		Message: record["message"].(string), FileName: file["name"].(string), FilePath: file["path"].(string),
		Function: record["function"].(string), Module: record["module"].(string), Line: line,
		ProcessID: pid, Timestamp: timestamp, Exception: normalizeJSON(record["exception"]),
	}, nil
}

func DecodeStatus(data []byte) (Status, error) {
	value, err := decode(data)
	if err != nil {
		return Status{}, err
	}
	payload := fields(value, "info", "metadata", "name", "status")
	stateValue, err := envelope(payload["status"])
	if !validFields(payload, textField, "name") || !validMetadata(payload) || err != nil {
		return Status{}, fmt.Errorf("invalid service status")
	}
	var result Status
	states := [...]string{"RUNNING", "BUSY", "IDLE", "ERROR"}
	if i, ok := unsigned(stateValue); ok && i < uint64(len(states)) {
		result.State = states[i]
	} else {
		for _, state := range states {
			if stateValue == state || unitVariant(stateValue, state) {
				result.State = state
			}
		}
	}
	if result.State == "" {
		return Status{}, fmt.Errorf("invalid status variant")
	}
	info := payload["info"]
	serviceValue, _ := envelope(info)
	service := fields(serviceValue, "hostname", "timestamp", "user", "versions")
	if !validFields(service, textField, "hostname", "user") {
		fallback, ok := info.(object)
		if !ok || !jsonValue(fallback) {
			return Status{}, fmt.Errorf("invalid service info")
		}
		return result, nil
	}
	if service["timestamp"] != nil && !validFields(service, numberField, "timestamp") {
		return result, nil
	}
	result.ServiceInfo = true
	if service["versions"] == nil {
		return result, nil
	}
	names := []string{"bec_ipython_client", "bec_lib", "bec_server", "bec_widgets", "ophyd_devices"}
	versions := fields(service["versions"], names...)
	if !validFields(versions, textField, names...) {
		result.ServiceInfo = false
		return result, nil
	}
	result.Versions = make(map[string]string, len(names))
	for _, field := range names {
		result.Versions[field] = versions[field].(string)
	}
	return result, nil
}

func DecodeMetrics(data []byte) (Metrics, error) {
	value, err := decode(data)
	if err != nil {
		return Metrics{}, err
	}
	payload := fields(value, "metadata", "metrics", "timestamp")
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
		innerValue, err := envelope(value)
		if err != nil {
			return Metrics{}, err
		}
		inner := fields(innerValue, "type_name", "value", "possible_values")
		if _, exists := inner["type_name"]; exists {
			if !validFields(inner, textField, "type_name") {
				return Metrics{}, fmt.Errorf("invalid metric type name")
			}
		}
		metric := Metric{Suffix: key}
		switch v := inner["value"].(type) {
		case string:
			if !utf8.ValidString(v) {
				return Metrics{}, fmt.Errorf("invalid metric string")
			}
			metric.Text = &v
			if raw := inner["possible_values"]; raw != nil {
				items, ok := raw.([]any)
				if !ok {
					return Metrics{}, fmt.Errorf("invalid possible values")
				}
				metric.Possible = make([]string, 0, len(items))
				for _, item := range items {
					s, ok := item.(string)
					if !ok || !utf8.ValidString(s) {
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
		_, ok := number(v)
		return ok
	}
}

// serde_json stores non-finite floating point values as null and promotes
// MessagePack float32 values to float64.
func normalizeJSON(value any) any {
	switch v := value.(type) {
	case float32:
		return normalizeJSON(float64(v))
	case float64:
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return nil
		}
		// Match serde_json's fixed-point window and preserve the float marker.
		scientific := strconv.FormatFloat(v, 'e', -1, 64)
		mantissa, exponent, _ := strings.Cut(scientific, "e")
		power, _ := strconv.Atoi(exponent)
		if power < -5 || power > 15 {
			return json.Number(mantissa + "e" + exponent[:1] + strconv.Itoa(max(power, -power)))
		}
		fixed := strconv.FormatFloat(v, 'f', -1, 64)
		if !strings.Contains(fixed, ".") {
			fixed += ".0"
		}
		return json.Number(fixed)
	case object:
		for key, item := range v {
			v[key] = normalizeJSON(item)
		}
	case []any:
		for i, item := range v {
			v[i] = normalizeJSON(item)
		}
	}
	return value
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
