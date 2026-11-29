package ingest

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bec-project/bec_log_ingestor/internal/config"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDownstreamPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		metrics bool
		code    int
		body    string
		want    outcome
	}{
		{"success", false, 204, "", accepted},
		{"old timestamp", false, 400, "timestamp too old", retimestamp},
		{"rate limited", true, 429, "", retry},
		{"Loki poisoned", false, 500, "unmarshalerDecoder: Value is string", rejected},
		{"Mimir no instances", true, 503, "InstancesCount <= 0", rejected},
		{"retry 5xx", true, 503, "unavailable", retry},
		{"permanent 4xx", true, 401, "unauthorized", rejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, p := "user", "pass"
			client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				if user, password, ok := r.BasicAuth(); !ok || user != u || password != p {
					t.Error("missing BasicAuth")
				}
				return &http.Response{StatusCode: tc.code, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			target := destination{"http://localhost", config.Auth{Username: &u, Password: &p}, tc.metrics}
			actual, _ := target.post(t.Context(), client, nil)
			if actual != tc.want {
				t.Fatalf("outcome %d, want %d", actual, tc.want)
			}
		})
	}
}

func TestCancelWhileMetricsQueueIsFull(t *testing.T) {
	for range 100 {
		ctx, cancel := context.WithCancel(t.Context())
		queue := make(chan series, 1)
		queue <- series{}
		done := make(chan bool, 1)
		go func() { done <- enqueue(ctx, queue, []series{{}}) }()
		cancel()
		select {
		case sent := <-done:
			if sent {
				t.Fatal("sent to full queue")
			}
		case <-time.After(time.Second):
			t.Fatal("worker blocked after cancellation")
		}
	}
}

func TestClassifyLongErrorBody(t *testing.T) {
	prefix := strings.Repeat("x", 4096-3)
	body := prefix + "timestamp too old" + strings.Repeat("x", 1<<20) + "InstancesCount <= 0"
	preview, old, permanent := classifyErrorBody(strings.NewReader(body), "InstancesCount <= 0")
	if preview != prefix[:200] || !old || !permanent {
		t.Fatalf("body classification failed, excerpt %q, stale=%v, permanent=%v", preview, old, permanent)
	}
}

func TestRedirectDropsAuthorizationAcrossOrigins(t *testing.T) {
	for _, url := range []string{"https://example.test:8443/other", "https://example.test/other", "http://example.test:8443/other"} {
		previous, err := http.NewRequest(http.MethodPost, "https://example.test:8443/push", nil)
		if err != nil {
			t.Fatal(err)
		}
		next, err := http.NewRequest(http.MethodPost, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		previous.SetBasicAuth("test", "password")
		next.SetBasicAuth("test", "password")
		if err := checkRedirect(next, []*http.Request{previous}); err != nil {
			t.Fatal(err)
		}
		_, _, hasAuth := next.BasicAuth()
		if hasAuth != (url == "https://example.test:8443/other") {
			t.Errorf("%s: has authentication %v", url, hasAuth)
		}
	}
}

func TestRedirectDoesNotRestoreAuthorization(t *testing.T) {
	first, _ := http.NewRequest(http.MethodPost, "https://example.test:8443/push", nil)
	second, _ := http.NewRequest(http.MethodPost, "https://example.test:443/relay", nil)
	third, _ := http.NewRequest(http.MethodPost, "https://example.test:443/push", nil)
	for _, req := range []*http.Request{first, second, third} {
		req.SetBasicAuth("test", "password")
	}
	if err := checkRedirect(second, []*http.Request{first}); err != nil {
		t.Fatal(err)
	}
	if err := checkRedirect(third, []*http.Request{first, second}); err != nil {
		t.Fatal(err)
	}
	if third.Header.Get("Authorization") != "" {
		t.Fatal("authorization was restored after the origin changed")
	}
}

func TestTimestampRescueIsBounded(t *testing.T) {
	user, password, url := "", "", "http://localhost"
	cfg := config.Config{}
	cfg.Loki.URL = &url
	cfg.Loki.Auth = config.Auth{Username: &user, Password: &password}
	cfg.Loki.Push = config.Interval{"Millis": 1}
	cfg.Metrics.URL = &url
	cfg.Metrics.Auth = cfg.Loki.Auth
	cfg.Metrics.Publish = config.Interval{"Millis": 1}
	for _, metrics := range []bool{false, true} {
		requests := 0
		client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			requests++
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader("timestamp too old"))}, nil
		})}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		var err error
		if metrics {
			queue := make(chan series, 1)
			queue <- series{labels: map[string]string{"__name__": "test"}}
			err = publishMetrics(ctx, cfg, client, queue)
		} else {
			ticks := newClock(cfg.Loki.Push)
			_, err = publishLogs(ctx, cfg, destination{url: url, auth: cfg.Loki.Auth}, client, &ticks, nil)
		}
		cancel()
		if err == nil || requests != 3 {
			t.Fatalf("metrics=%v requests=%d error=%v", metrics, requests, err)
		}
	}
}
