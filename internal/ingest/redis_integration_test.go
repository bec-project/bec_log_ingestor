package ingest

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/bec-project/bec_log_ingestor/internal/config"
	"github.com/redis/go-redis/v9"
	"go.uber.org/goleak"
)

func TestServiceCancellationWithRedis(t *testing.T) {
	if os.Getenv("BEC_LOCAL_INTEGRATION") != "1" {
		t.Skip("enable with BEC_LOCAL_INTEGRATION=1")
	}
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	directory := t.TempDir()
	redisServer := exec.CommandContext(ctx, "redis-server", "--bind", "127.0.0.1", "--port", strconv.Itoa(port),
		"--dir", directory, "--save", "", "--appendonly", "no")
	if err := redisServer.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = redisServer.Process.Kill(); _ = redisServer.Wait() }()
	redisClient := redis.NewClient(&redis.Options{Addr: fmt.Sprintf("127.0.0.1:%d", port), MaxRetries: -1})
	defer redisClient.Close()
	for redisClient.Ping(ctx).Err() != nil {
		if !wait(ctx, 10*time.Millisecond) {
			t.Fatal("Redis failed to start")
		}
	}
	if err := redisClient.XAdd(ctx, &redis.XAddArgs{Stream: "user/log", Values: map[string]string{"no_data": "seed"}}).Err(); err != nil {
		t.Fatal(err)
	}
	captured := make(chan struct{}, 1)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
		select {
		case captured <- struct{}{}:
		default:
		}
	}))
	defer endpoint.Close()
	path := filepath.Join(directory, "config.toml")
	body := fmt.Sprintf(`[redis]
blocktime_millis = 0
[redis.url]
url = "redis://127.0.0.1"
port = %d
[loki]
url = %q
auth = { username = "", password = "" }
[metrics]
url = %q
auth = { username = "", password = "" }
[metrics.dynamic]
test = { read_type = "PubSub", key = "user/metrics" }
`, port, endpoint.URL, endpoint.URL)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	for range 3 {
		runContext, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- Run(runContext, cfg) }()
		select {
		case <-captured:
		case <-runContext.Done():
			stop()
			t.Fatal("expected built-in metrics")
		}
		for {
			subscriptions, err := redisClient.PubSubNumSub(runContext, "user/metrics").Result()
			if err != nil {
				stop()
				t.Fatal(err)
			}
			if subscriptions["user/metrics"] == 1 {
				break
			}
			if !wait(runContext, 10*time.Millisecond) {
				stop()
				t.Fatal("expected active Pub/Sub subscription")
			}
		}
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("blocked Redis or Pub/Sub read survived cancellation")
		}
	}
}
