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
