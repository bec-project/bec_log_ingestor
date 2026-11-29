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
	if previous.Header.Get("Authorization") == "" || next.URL.Scheme != previous.URL.Scheme || !strings.EqualFold(next.URL.Host, previous.URL.Host) {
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
	permanent := "unmarshalerDecoder: Value is string"
	if d.metrics {
		permanent = "InstancesCount <= 0"
	}
	text, oldTimestamp, permanentError := classifyErrorBody(res.Body, permanent)
	if oldTimestamp {
		return retimestamp, nil
	}
	err = fmt.Errorf("downstream HTTP %d: %s", res.StatusCode, text)
	if res.StatusCode == 429 || (res.StatusCode >= 500 && res.StatusCode < 600 && !permanentError) {
		return retry, err
	}
	return rejected, err
}

// Check the entire error response for the reference's retry markers while
// retaining only a short diagnostic excerpt. Keep enough bytes between reads
// to detect a marker that crosses a chunk boundary.
func classifyErrorBody(body io.Reader, permanent string) (string, bool, bool) {
	const old = "timestamp too old"
	var window [4096]byte
	var excerpt [200]byte
	keep := max(len(old), len(permanent)) - 1
	var retained, excerptLen int
	var oldTimestamp, permanentError bool
	for {
		n, err := body.Read(window[retained:])
		excerptLen += copy(excerpt[excerptLen:], window[retained:retained+n])
		end := retained + n
		oldTimestamp = oldTimestamp || bytes.Contains(window[:end], []byte(old))
		permanentError = permanentError || bytes.Contains(window[:end], []byte(permanent))
		if err == io.EOF {
			return string(excerpt[:excerptLen]), oldTimestamp, permanentError
		}
		if err != nil {
			return "[Unable to decode response text!]", false, false
		}
		retained = min(keep, end)
		copy(window[:retained], window[end-retained:end])
	}
}
