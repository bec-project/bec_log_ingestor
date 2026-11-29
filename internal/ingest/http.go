package ingest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/bec-project/bec_log_ingestor/internal/config"
)

type destination struct {
	url     string
	auth    config.Auth
	metrics bool
}

type outcome int

const (
	accepted outcome = iota
	retry
	retimestamp
	rejected
)

func checkRedirect(next *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("too many downstream redirects")
	}
	previous := via[len(via)-1]
	if next.URL.Scheme != previous.URL.Scheme || !strings.EqualFold(next.URL.Host, previous.URL.Host) {
		next.Header.Del("Authorization")
	}
	return nil
}

func (d destination) post(ctx context.Context, client *http.Client, payload []byte) (outcome, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(payload))
	if err != nil {
		return retry, fmt.Errorf("invalid downstream URL")
	}
	req.SetBasicAuth(*d.auth.Username, *d.auth.Password)
	if d.metrics {
		req.Header.Set("Content-Type", "application/x-protobuf")
		req.Header.Set("Content-Encoding", "snappy")
		req.Header.Set("User-Agent", "bec_log_ingestor v"+Version)
	} else {
		req.Header.Set("Content-Type", "application/json")
		req.Header["User-Agent"] = nil
	}
	res, err := client.Do(req)
	if err != nil {
		return retry, fmt.Errorf("downstream request failed: %T", err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return accepted, nil
	}
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	text := string(body)
	if strings.Contains(text, "timestamp too old") {
		return retimestamp, nil
	}
	permanent := "unmarshalerDecoder: Value is string"
	if d.metrics {
		permanent = "InstancesCount <= 0"
	}
	err = fmt.Errorf("downstream HTTP %d: %.200s", res.StatusCode, text)
	if res.StatusCode == 429 || (res.StatusCode >= 500 && res.StatusCode < 600 && !strings.Contains(text, permanent)) {
		return retry, err
	}
	return rejected, err
}
