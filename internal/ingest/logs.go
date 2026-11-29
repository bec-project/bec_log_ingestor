package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bec-project/bec_log_ingestor/beccodec"
	"github.com/bec-project/bec_log_ingestor/internal/config"
	"github.com/redis/go-redis/v9"
)

func runLogs(ctx context.Context, cfg config.Config, options *redis.Options, httpClient *http.Client) error {
	client := redis.NewClient(options)
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	connect := func() (string, error) {
		delay := 300 * time.Millisecond
		for range 8 {
			key, err := logStream(ctx, client, cfg.Redis.Group)
			if err == nil {
				return key, nil
			}
			warn("Redis log stream unavailable, retrying in %s: %v", delay, err)
			if !wait(ctx, delay) {
				return "", ctx.Err()
			}
			delay *= 2
		}
		return "", fmt.Errorf("exhausted Redis stream setup retries")
	}
	key, err := connect()
	if err != nil {
		return err
	}
	ack := func(source string, ids []string) error {
		for attempt := 0; len(ids) > 0; attempt++ {
			if attempt >= 8 {
				return fmt.Errorf("ACK retries exhausted for stream %q", source)
			}
			if err := client.XAck(ctx, source, cfg.Redis.Group, ids...).Err(); err == nil {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !wait(ctx, 300*time.Millisecond) {
				return ctx.Err()
			}
		}
		return nil
	}
	publisher := destination{url: *cfg.Loki.URL, auth: cfg.Loki.Auth}
	ticks := newClock(cfg.Loki.Push)
	cursor := "0"
	for wait(ctx, 10*time.Millisecond) {
		streams, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: cfg.Redis.Group, Consumer: cfg.Redis.Consumer,
			Streams: []string{key, cursor}, Count: int64(cfg.Redis.ChunkSize),
			Block: time.Duration(cfg.Redis.BlockMillis) * time.Millisecond,
		}).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			previous := key
			key, err = connect()
			if err != nil {
				return err
			}
			if key != previous {
				cursor = "0"
			}
			continue
		}
		source := key
		var ids, skipped []string
		var records []beccodec.Log
		malformed := false
		if len(streams) > 0 {
			for _, message := range streams[0].Messages {
				data, exists := message.Values["data"]
				if !exists {
					skipped = append(skipped, message.ID)
					continue
				}
				ids = append(ids, message.ID)
				if malformed {
					continue
				}
				raw, ok := data.(string)
				if !ok {
					malformed = true
					continue
				}
				record, err := beccodec.DecodeLog([]byte(raw))
				if err != nil {
					warn("Unable to decode Redis log %s: %v", message.ID, err)
					malformed = true
				} else {
					records = append(records, record)
				}
			}
		}
		if len(skipped) > 0 {
			cursor = skipped[len(skipped)-1]
		} else if len(ids) > 0 {
			cursor = ids[len(ids)-1]
		}
		if err := ack(source, skipped); err != nil {
			return err
		}
		if len(ids) == 0 {
			cursor = ">"
			continue
		}
		if malformed {
			records = []beccodec.Log{{
				Service: "bec_log_ingestor", Level: "ERROR",
				Message:   "Error in ingestor processing log messages from Redis! Check log ingestor output for details.",
				Timestamp: float64(time.Now().UnixMilli()) / 1000,
			}}
		}
		if !ticks.tick(ctx) {
			return ctx.Err()
		}
		permanent, err := publishLogs(ctx, cfg, publisher, httpClient, &ticks, records)
		if err != nil {
			return err
		}
		if err := ack(source, ids); err != nil {
			return err
		}
		if permanent {
			return fmt.Errorf("acknowledged permanently rejected Loki batch")
		}
	}
	return ctx.Err()
}

func logStream(ctx context.Context, client *redis.Client, group string) (string, error) {
	user, err := client.Exists(ctx, "user/log").Result()
	if err != nil {
		return "", err
	}
	info, err := client.Exists(ctx, "info/log").Result()
	if err != nil {
		return "", err
	}
	key := "user/log"
	if user == 0 {
		if info == 0 {
			return "", fmt.Errorf("no logging endpoint found")
		}
		key = "info/log"
	}
	if err := client.XGroupCreate(ctx, key, group, "0").Err(); err != nil && !strings.HasPrefix(err.Error(), "BUSYGROUP ") {
		return "", err
	}
	return key, nil
}

func publishLogs(ctx context.Context, cfg config.Config, target destination, client *http.Client, ticks *clock, records []beccodec.Log) (bool, error) {
	body, err := lokiBody(cfg, records)
	if err != nil {
		return false, err
	}
	attempts := 0
	rescues := 0
	for {
		result, err := target.post(ctx, client, body)
		switch result {
		case accepted:
			return false, nil
		case rejected:
			warn("Loki permanently rejected %d logs: %v", len(records), err)
			return true, nil
		case retimestamp:
			rescues++
			if rescues >= 3 {
				return false, fmt.Errorf("downstream Loki repeatedly rejected refreshed timestamps")
			}
			now := float64(time.Now().UnixMilli()) / 1000
			for i := range records {
				records[i].Timestamp = now
			}
			attempts = 0
			body, err = lokiBody(cfg, records)
			if err != nil {
				return false, err
			}
		case retry:
			attempts++
			if attempts == 3 {
				return false, err
			}
			warn("Loki publish attempt %d failed: %v", attempts, err)
			if !wait(ctx, 5*time.Second) {
				return false, ctx.Err()
			}
		}
		if !ticks.tick(ctx) {
			return false, ctx.Err()
		}
	}
}

type logStreamPayload struct {
	Labels  map[string]string `json:"stream"`
	Entries [][3]any          `json:"values"`
}

func lokiBody(cfg config.Config, records []beccodec.Log) ([]byte, error) {
	type streamKey struct{ level, service string }
	groups := make(map[streamKey][][3]any)
	for _, record := range records {
		key := streamKey{record.Level, record.Service}
		groups[key] = append(groups[key], [3]any{
			strconv.FormatInt(signedTimestamp(record.Timestamp*1e9), 10), record.Message,
			map[string]string{
				"file_name": record.FileName, "file_location": record.FilePath, "function": record.Function,
				"line": strconv.FormatUint(record.Line, 10), "module": record.Module, "beamline_name": cfg.Loki.Beamline,
				"proc_id": strconv.FormatUint(record.ProcessID, 10), "exception": stringifyException(record.Exception),
			},
		})
	}
	keys := make([]streamKey, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].level == keys[j].level {
			return keys[i].service < keys[j].service
		}
		return keys[i].level < keys[j].level
	})
	streams := make([]logStreamPayload, 0, len(keys))
	for _, key := range keys {
		streams = append(streams, logStreamPayload{
			Labels:  map[string]string{"label": "bec_logs", "hostname": cfg.Hostname, "level": key.level, "service_name": key.service},
			Entries: groups[key],
		})
	}
	return json.Marshal(struct {
		Streams []logStreamPayload `json:"streams"`
	}{streams})
}

func stringifyException(value any) string {
	if value == nil {
		return "None"
	}
	if text, ok := value.(string); ok {
		return text
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return "None"
	}
	return strings.TrimSuffix(buf.String(), "\n")
}
