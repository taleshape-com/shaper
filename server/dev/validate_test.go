// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type stubValidateRequester struct {
	responses []*http.Response
	calls     int
}

func (s *stubValidateRequester) DoRequest(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	idx := s.calls
	if idx >= len(s.responses) {
		idx = len(s.responses) - 1
	}
	s.calls++
	return s.responses[idx], nil
}

func makeResponse(status int, retryAfter string, body string) *http.Response {
	h := make(http.Header)
	if retryAfter != "" {
		h.Set("Retry-After", retryAfter)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestDoValidateRequest_RetriesOn429(t *testing.T) {
	client := &stubValidateRequester{
		responses: []*http.Response{
			makeResponse(http.StatusTooManyRequests, "1", `{"error":"rate limited"}`),
			makeResponse(http.StatusTooManyRequests, "2", `{"error":"rate limited"}`),
			makeResponse(http.StatusOK, "", `{"valid":true}`),
		},
	}

	var waits []time.Duration
	sleepFn := func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}

	resp, err := doValidateRequest(context.Background(), client, []byte(`{"type":"dashboard","sql":"SELECT 1"}`), "dash.dashboard.sql", sleepFn)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if client.calls != 3 {
		t.Fatalf("expected 3 calls, got %d", client.calls)
	}
	if len(waits) != 2 || waits[0] != time.Second || waits[1] != 2*time.Second {
		t.Fatalf("unexpected wait durations: %v", waits)
	}
}

func TestDoValidateRequest_ExhaustsRetries(t *testing.T) {
	responses := make([]*http.Response, maxValidateRateLimitRetries+1)
	for i := range responses {
		responses[i] = makeResponse(http.StatusTooManyRequests, "1", `{"error":"rate limited"}`)
	}
	client := &stubValidateRequester{responses: responses}

	var waits int
	sleepFn := func(ctx context.Context, d time.Duration) error {
		waits++
		return nil
	}

	resp, err := doValidateRequest(context.Background(), client, []byte(`{}`), "dash.dashboard.sql", sleepFn)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after exhausting retries, got %d", resp.StatusCode)
	}
	if client.calls != maxValidateRateLimitRetries+1 {
		t.Fatalf("expected %d calls, got %d", maxValidateRateLimitRetries+1, client.calls)
	}
	if waits != maxValidateRateLimitRetries {
		t.Fatalf("expected %d sleeps, got %d", maxValidateRateLimitRetries, waits)
	}
}

func TestDoValidateRequest_RespectsContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := &stubValidateRequester{
		responses: []*http.Response{
			makeResponse(http.StatusTooManyRequests, "60", `{"error":"rate limited"}`),
		},
	}

	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	_, err := doValidateRequest(ctx, client, []byte(`{}`), "dash.dashboard.sql", sleepWithContext)
	if err == nil {
		t.Fatalf("expected context cancellation error")
	}
}

func TestParseRetryAfter(t *testing.T) {
	if got := parseRetryAfter("5", 0); got != 5*time.Second {
		t.Errorf("expected 5s, got %v", got)
	}
	if got := parseRetryAfter("120", 0); got != maxValidateRetryAfter {
		t.Errorf("expected capped %v, got %v", maxValidateRetryAfter, got)
	}
	if got := parseRetryAfter("", 0); got != 1*time.Second {
		t.Errorf("expected 1s fallback, got %v", got)
	}
	if got := parseRetryAfter("invalid", 2); got != 4*time.Second {
		t.Errorf("expected 4s exponential backoff, got %v", got)
	}
	futureDate := time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(futureDate, 0); got < 8*time.Second || got > 11*time.Second {
		t.Errorf("expected ~10s from HTTP-date, got %v", got)
	}
}
