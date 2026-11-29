// Package ingest runs the Redis-to-Loki and Redis-to-Mimir services.
package ingest

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bec-project/bec_log_ingestor/internal/config"
	"github.com/redis/go-redis/v9"
)

var Version = "1.14.6"

var ErrUnavailable = errors.New("service unavailable")

func Run(ctx context.Context, cfg config.Config) error {
	if !cfg.Logging && !cfg.CollectMetrics {
		return ErrUnavailable
	}
	url := cfg.RedisURL()
	if scheme, rest, ok := strings.Cut(url, "://"); ok {
		switch scheme {
		case "valkey":
			url = "redis://" + rest
		case "valkeys":
			url = "rediss://" + rest
		case "redis+unix", "valkey+unix":
			url = "unix://" + rest
		}
	}
	options, err := redis.ParseURL(url)
	if err != nil {
		return fmt.Errorf("%w: invalid Redis URL", ErrUnavailable)
	}
	options.Protocol = 2
	options.MaxRetries = -1
	options.DisableIdentity = true
	options.ContextTimeoutEnabled = true
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: checkRedirect}
	defer func() { cancel(); workers.Wait(); client.CloseIdleConnections() }()
	result := make(chan error, 2)
	launch := func(run func() error) {
		workers.Add(1)
		go func() { defer workers.Done(); result <- run() }()
	}
	if cfg.CollectMetrics {
		launch(func() error { return runMetrics(ctx, cfg, options, client) })
	}
	if cfg.Logging {
		launch(func() error { return runLogs(ctx, cfg, options, client) })
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-result:
			if ctx.Err() != nil {
				return nil
			}
			// A metrics startup failure historically leaves the log service running.
			if err == nil && cfg.Logging {
				continue
			}
			if err == nil {
				return ErrUnavailable
			}
			return fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
	}
}

func wait(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// clock preserves the immediate first tick and catches up after delays.
type clock struct {
	next   time.Time
	period time.Duration
}

func newClock(interval config.Interval) clock {
	duration, _ := interval.Duration()
	return clock{next: time.Now(), period: duration}
}

func (c *clock) tick(ctx context.Context) bool {
	delay := time.Until(c.next)
	c.next = c.next.Add(c.period)
	if delay <= 0 {
		return ctx.Err() == nil
	}
	return wait(ctx, delay)
}

func signedTimestamp(value float64) int64 {
	switch {
	case math.IsNaN(value):
		return 0
	case value >= float64(math.MaxInt64):
		return math.MaxInt64
	case value <= float64(math.MinInt64):
		return math.MinInt64
	default:
		return int64(value)
	}
}

func warn(format string, args ...any) { log.Printf(format, args...) }
