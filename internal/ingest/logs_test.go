package ingest

import (
	"encoding/json"
	"math"
	"strconv"
	"testing"

	"github.com/bec-project/bec_log_ingestor/beccodec"
	"github.com/bec-project/bec_log_ingestor/internal/config"
)

func TestLokiGroupsEveryLogLevel(t *testing.T) {
	cfg := config.Config{Hostname: "test-host"}
	cfg.Loki.Beamline = "test-beamline"
	const message = "Device callback failed \"after startup\"\nnext line"
	levels := []string{"CRITICAL", "DEBUG", "ERROR", "INFO", "SUCCESS", "TRACE", "WARNING"}
	logs := make([]beccodec.Log, 0, len(levels)+1)
	for _, level := range levels {
		logs = append(logs, beccodec.Log{Service: "DeviceServer", Level: level, Message: message,
			FileName: "instrument.py", ProcessID: math.MaxUint64, Timestamp: 1e30,
			Exception: map[string]any{"type": "RuntimeError", "status": 7},
		})
	}
	logs = append(logs, logs[2])
	body, err := lokiBody(cfg, logs)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct{ Streams []logStreamPayload }
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Streams) != len(levels) {
		t.Fatalf("got %d streams, want %d", len(payload.Streams), len(levels))
	}
	for i, stream := range payload.Streams {
		level := levels[i]
		if stream.Labels["level"] != level || stream.Labels["hostname"] != "test-host" || stream.Labels["service_name"] != "DeviceServer" {
			t.Errorf("unexpected stream labels %v", stream.Labels)
		}
		count := 1
		if level == "ERROR" {
			count = 2
		}
		if len(stream.Entries) != count {
			t.Fatalf("%s has %d entries, want %d", level, len(stream.Entries), count)
		}
		for _, entry := range stream.Entries {
			metadata, ok := entry[2].(map[string]any)
			if entry[0] != strconv.FormatInt(math.MaxInt64, 10) || entry[1] != message || !ok ||
				metadata["exception"] != `{"status":7,"type":"RuntimeError"}` || metadata["proc_id"] != strconv.FormatUint(math.MaxUint64, 10) {
				t.Errorf("unexpected Loki entry %v", entry)
			}
		}
	}
}
