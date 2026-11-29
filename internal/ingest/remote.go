package ingest

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sort"
	"time"

	"github.com/bec-project/bec_log_ingestor/internal/config"
	"github.com/golang/snappy"
	"google.golang.org/protobuf/encoding/protowire"
)

const metricBatchSize = 100

func publishMetrics(ctx context.Context, cfg config.Config, client *http.Client, queue <-chan series) error {
	target := destination{url: *cfg.Metrics.URL, auth: cfg.Metrics.Auth, metrics: true}
	ticks := newClock(cfg.Metrics.Publish)
	batch := make([]series, 0, metricBatchSize)
	var body []byte
	attempts := 0
	rescues := 0
	for ticks.tick(ctx) {
		if len(batch) == 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case point := <-queue:
				batch = append(batch, point)
			}
		collect:
			for len(batch) < cap(batch) {
				select {
				case point := <-queue:
					batch = append(batch, point)
				default:
					break collect
				}
			}
			body = encodeMetrics(batch)
		}
		result, err := target.post(ctx, client, body)
		switch result {
		case accepted, rejected:
			if err != nil {
				warn("Dropping %d permanently rejected metrics: %v", len(batch), err)
			}
			clear(batch)
			batch = batch[:0]
			attempts = 0
			rescues = 0
		case retimestamp:
			rescues++
			if rescues >= 3 {
				return fmt.Errorf("downstream Mimir repeatedly rejected refreshed timestamps")
			}
			now := time.Now().UnixMilli()
			for i := range batch {
				batch[i].timestamp = now
			}
			body = encodeMetrics(batch)
			attempts = 0
		case retry:
			attempts++
			if attempts >= 3 {
				return fmt.Errorf("retries to Mimir exhausted: %w", err)
			}
			warn("Mimir publish attempt %d failed: %v", attempts, err)
			if !wait(ctx, 5*time.Second) {
				return ctx.Err()
			}
		}
	}
	return ctx.Err()
}

// encodeMetrics uses the field numbers in src/prometheus_write.proto.
func encodeMetrics(batch []series) []byte {
	var request, timeseries, label, sample []byte
	var names []string
	for _, point := range batch {
		names = names[:0]
		timeseries = timeseries[:0]
		for name := range point.labels {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			label = label[:0]
			label = protowire.AppendString(protowire.AppendTag(label, 1, protowire.BytesType), name)
			label = protowire.AppendString(protowire.AppendTag(label, 2, protowire.BytesType), point.labels[name])
			timeseries = protowire.AppendBytes(protowire.AppendTag(timeseries, 1, protowire.BytesType), label)
		}
		sample = sample[:0]
		sample = protowire.AppendFixed64(protowire.AppendTag(sample, 1, protowire.Fixed64Type), math.Float64bits(point.value))
		sample = protowire.AppendVarint(protowire.AppendTag(sample, 2, protowire.VarintType), uint64(point.timestamp))
		timeseries = protowire.AppendBytes(protowire.AppendTag(timeseries, 2, protowire.BytesType), sample)
		request = protowire.AppendBytes(protowire.AppendTag(request, 1, protowire.BytesType), timeseries)
	}
	return snappy.Encode(nil, request)
}
