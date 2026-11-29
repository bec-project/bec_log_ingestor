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
	"github.com/vmihailenco/msgpack/v5"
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
	verifySnapshotHandoff(t, redisClient)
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

// A hook changes the stored state after the first GET, then queues a duplicate
// and a newer update after the reconciliation GET but before its result is used.
type snapshotHook struct {
	after func()
}

func (h snapshotHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h snapshotHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h snapshotHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if cmd.Name() == "get" {
			h.after()
		}
		return err
	}
}

func verifySnapshotHandoff(t *testing.T, writer *redis.Client) {
	t.Helper()
	key := "test:snapshot-handoff"
	message := func(value int) []byte {
		wrap := func(data any) map[string]any {
			return map[string]any{"__bec_codec__": map[string]any{"encoder_name": "BEC", "type_name": "test", "data": data}}
		}
		data, err := msgpack.Marshal(wrap(map[string]any{"timestamp": float64(value),
			"metrics": map[string]any{"_state": wrap(map[string]any{"value": value})}}))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if err := writer.Set(t.Context(), key, message(1), 0).Err(); err != nil {
		t.Fatal(err)
	}
	reader := redis.NewClient(writer.Options())
	defer reader.Close()
	gets := 0
	reader.AddHook(snapshotHook{after: func() {
		gets++
		if gets == 1 {
			if err := writer.Set(t.Context(), key, message(2), 0).Err(); err != nil {
				t.Error(err)
			}
		} else if gets == 2 {
			for _, value := range []int{2, 3} {
				if err := writer.Publish(t.Context(), key, message(value)).Err(); err != nil {
					t.Error(err)
				}
			}
		}
	}})
	ctx, cancel := context.WithCancel(t.Context())
	queue := make(chan series, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		subscribeMetric(ctx, reader, key, map[string]string{"__name__": "test"}, "test", queue)
	}()
	defer func() { cancel(); <-done }()
	for _, want := range []float64{2, 3} {
		select {
		case point := <-queue:
			if point.value != want {
				t.Fatalf("got %v, want %v", point.value, want)
			}
		case <-time.After(time.Second):
			t.Fatal("snapshot handoff lost an update")
		}
	}
}
