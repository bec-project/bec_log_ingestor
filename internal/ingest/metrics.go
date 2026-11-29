package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/bec-project/bec_log_ingestor/beccodec"
	"github.com/bec-project/bec_log_ingestor/internal/config"
	"github.com/redis/go-redis/v9"
)

const metricQueueSize = 4096

type series struct {
	labels    map[string]string
	timestamp int64
	value     float64
}

type sampleFunc func(context.Context) ([]series, bool)

func runMetrics(ctx context.Context, cfg config.Config, options *redis.Options, httpClient *http.Client) error {
	client := redis.NewClient(options)
	defer client.Close()
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	stopClient := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer func() { cancel(); workers.Wait(); stopClient() }()
	for {
		if err := client.Ping(ctx).Err(); err == nil {
			break
		} else {
			warn("Metrics Redis startup failed, retrying: %v", err)
		}
		if !wait(ctx, time.Second) {
			return ctx.Err()
		}
	}
	queue := make(chan series, metricQueueSize)
	start := func(run func()) {
		workers.Add(1)
		go func() { defer workers.Done(); run() }()
	}
	labels := func(name string) map[string]string {
		return map[string]string{"__name__": name, "beamline": cfg.Loki.Beamline, "hostname": cfg.Hostname}
	}
	watchdog, _ := cfg.Metrics.Watchdog.Duration()
	watchdogStart := time.Now()
	startPoller := func(period time.Duration, sample sampleFunc) {
		start(func() {
			for ctx.Err() == nil {
				ticks := clock{next: time.Now(), period: period}
				for ticks.tick(ctx) {
					points, keepRunning := sample(ctx)
					if !keepRunning {
						break
					}
					if !enqueue(ctx, queue, points) {
						return
					}
				}
				elapsed := time.Since(watchdogStart)
				if !wait(ctx, watchdog-elapsed%watchdog) {
					return
				}
			}
		})
	}
	system := newSystemSampler()
	for name, definition := range map[string]struct {
		seconds int
		sample  sampleFunc
	}{
		"cpu_usage_pc": {60, systemSample(labels("cpu_usage_pc"), system.cpuUsage)},
		"ram_used_bytes": {60, systemSample(labels("ram_used_bytes"), func() (float64, error) {
			used, _, err := system.memory()
			return used, err
		})},
		"ram_avail_bytes": {60, systemSample(labels("ram_avail_bytes"), func() (float64, error) {
			_, available, err := system.memory()
			return available, err
		})},
		"deployment":       {60, deploymentSample(client, labels("deployment"))},
		"service_statuses": {20, statusSample(client, labels("service_statuses"))},
	} {
		if _, overridden := cfg.Metrics.Dynamic[name]; overridden {
			continue
		}
		period := time.Duration(definition.seconds) * time.Second
		if configured, ok := cfg.Metrics.Intervals[name]; ok {
			period, _ = configured.Duration()
		}
		startPoller(period, definition.sample)
	}
	for name, metric := range cfg.Metrics.Dynamic {
		base := labels(name)
		if metric.Poll > 0 {
			startPoller(metric.Poll, func(ctx context.Context) ([]series, bool) {
				data, err := client.Get(ctx, *metric.Key).Bytes()
				if err != nil || len(data) == 0 {
					return nil, true
				}
				return dynamicSeries(data, base, "polling_metric"), true
			})
		} else {
			start(func() { subscribeMetric(ctx, client, *metric.Key, base, name, queue) })
		}
	}
	return publishMetrics(ctx, cfg, httpClient, queue)
}

func enqueue(ctx context.Context, queue chan<- series, points []series) bool {
	for _, point := range points {
		select {
		case <-ctx.Done():
			return false
		case queue <- point:
		}
	}
	return true
}

func dynamicSeries(data []byte, base map[string]string, multiplexName string) []series {
	decoded, err := beccodec.DecodeMetrics(data)
	if err != nil {
		warn("Invalid dynamic metric message: %v", err)
		return nil
	}
	var points []series
	for _, metric := range decoded.Values {
		ts := time.Now().UnixMilli()
		if decoded.Timestamp != nil {
			ts = signedTimestamp(*decoded.Timestamp * 1000)
		}
		labels := maps.Clone(base)
		labels["__name__"] += metric.Suffix
		if metric.Text == nil {
			points = append(points, series{labels, ts, metric.Number})
			continue
		}
		points = multiplex(points, labels, ts, multiplexName+metric.Suffix, *metric.Text, metric.Possible)
	}
	return points
}

func multiplex(points []series, base map[string]string, ts int64, name, current string, possible []string) []series {
	for _, value := range possible {
		labels := maps.Clone(base)
		labels["__submetric_name__"], labels["__submetric_value__"] = name, value
		sample := 0.0
		if current == value {
			sample = 1
		}
		points = append(points, series{labels, ts, sample})
	}
	return points
}

func subscribeMetric(ctx context.Context, client *redis.Client, key string, labels map[string]string, name string, queue chan<- series) {
	for ctx.Err() == nil {
		_, err := client.Get(ctx, key).Bytes()
		if err != nil && !errors.Is(err, redis.Nil) && ctx.Err() == nil {
			warn("Could not read stored Pub/Sub metric %q: %v", name, err)
		}
		sub := client.Subscribe(ctx, key)
		stop := context.AfterFunc(ctx, func() { _ = sub.Close() })
		if _, err := sub.Receive(ctx); err != nil {
			stop()
			_ = sub.Close()
			if !wait(ctx, 5*time.Second) {
				return
			}
			continue
		}
		// Reconcile after Redis confirms the subscription. Updates queued during
		// the GET are filtered against this snapshot to avoid replaying older state.
		snapshot, err := client.Get(ctx, key).Bytes()
		if err != nil && !errors.Is(err, redis.Nil) {
			stop()
			_ = sub.Close()
			if !wait(ctx, 5*time.Second) {
				return
			}
			continue
		}
		points := dynamicSeriesIfPresent(snapshot, labels, name)
		floor := make(map[string]series, len(points))
		for _, point := range points {
			identity, _ := json.Marshal(point.labels)
			floor[string(identity)] = point
		}
		if !enqueue(ctx, queue, points) {
			stop()
			_ = sub.Close()
			return
		}
		for ctx.Err() == nil {
			msg, err := sub.ReceiveMessage(ctx)
			if err != nil {
				break
			}
			points := dynamicSeries([]byte(msg.Payload), labels, name)
			filtered := points[:0]
			for _, point := range points {
				identity, _ := json.Marshal(point.labels)
				if previous, ok := floor[string(identity)]; ok {
					if point.timestamp < previous.timestamp ||
						(point.timestamp == previous.timestamp && point.value == previous.value) {
						continue
					}
					delete(floor, string(identity))
				}
				filtered = append(filtered, point)
			}
			if !enqueue(ctx, queue, filtered) {
				break
			}
		}
		stop()
		_ = sub.Close()
		if !wait(ctx, 5*time.Second) {
			return
		}
	}
}

func deploymentSample(client *redis.Client, base map[string]string) sampleFunc {
	return func(ctx context.Context) ([]series, bool) {
		data, err := client.Get(ctx, "user/services/status/DeviceServer").Bytes()
		if err != nil || len(data) == 0 {
			return nil, true
		}
		status, err := beccodec.DecodeStatus(data)
		if err != nil {
			return nil, true
		}
		if status.Versions == nil {
			return nil, false
		}
		labels := maps.Clone(base)
		maps.Copy(labels, status.Versions)
		return []series{{labels, time.Now().UnixMilli(), 1}}, true
	}
}

func statusSample(client *redis.Client, base map[string]string) sampleFunc {
	services := [...]struct{ key, label string }{
		{"ScanBundler", "scanbundler_status"}, {"DeviceServer", "deviceserver_status"},
		{"ScanServer", "scanserver_status"}, {"SciHub", "scihub_status"}, {"FileWriterManager", "filewritermanager_status"},
	}
	possible := []string{"OFFLINE", "RUNNING", "BUSY", "IDLE", "ERROR", "STATUS_MESSAGE_PARSE_ERROR"}
	return func(ctx context.Context) ([]series, bool) {
		var statuses [len(services)]string
		for i, service := range services {
			data, err := client.Get(ctx, "user/services/status/"+service.key).Bytes()
			if err != nil && !errors.Is(err, redis.Nil) {
				return nil, true
			}
			status := "OFFLINE"
			if len(data) > 0 {
				decoded, err := beccodec.DecodeStatus(data)
				if err != nil {
					status = "STATUS_MESSAGE_PARSE_ERROR"
				} else {
					status = decoded.State
				}
			}
			statuses[i] = status
		}
		ts := time.Now().UnixMilli()
		points := make([]series, 0, len(services)*len(possible))
		for i, service := range services {
			points = multiplex(points, base, ts, service.label, statuses[i], possible)
		}
		return points, true
	}
}

func systemSample(base map[string]string, read func() (float64, error)) sampleFunc {
	return func(context.Context) ([]series, bool) {
		result, err := read()
		if err != nil {
			warn("System metric %s failed: %v", base["__name__"], err)
			return nil, true
		}
		return []series{{base, time.Now().UnixMilli(), result}}, true
	}
}

func dynamicSeriesIfPresent(data []byte, labels map[string]string, name string) []series {
	if len(data) == 0 {
		return nil
	}
	return dynamicSeries(data, labels, name)
}
