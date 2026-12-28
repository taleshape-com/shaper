// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type stubValidateRequester struct {
	responses []*http.Response
	err       error
	calls     int
}

func (s *stubValidateRequester) DoRequest(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	idx := s.calls - 1
	if idx >= len(s.responses) {
		idx = len(s.responses) - 1
	}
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
			makeResponse(http.StatusTooManyRequests, "1", `{"error":"rate limited"}`),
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
	if len(waits) != 2 || waits[0] != time.Second || waits[1] != time.Second {
		t.Fatalf("unexpected wait durations: %v", waits)
	}
}

func TestDoValidateRequest_DoesNotRetryNon429(t *testing.T) {
	client := &stubValidateRequester{
		responses: []*http.Response{
			makeResponse(http.StatusInternalServerError, "", `{"error":"boom"}`),
		},
	}
	sleepFn := func(ctx context.Context, d time.Duration) error {
		t.Fatalf("sleep should not be called for non-429 responses")
		return nil
	}

	resp, err := doValidateRequest(context.Background(), client, []byte(`{}`), "dash.dashboard.sql", sleepFn)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", resp.StatusCode)
	}
	if client.calls != 1 {
		t.Fatalf("expected 1 call, got %d", client.calls)
	}
}

func TestDoValidateRequest_PropagatesRequestError(t *testing.T) {
	wantErr := errors.New("network failure")
	client := &stubValidateRequester{err: wantErr}

	_, err := doValidateRequest(context.Background(), client, []byte(`{}`), "dash.dashboard.sql", sleepWithContext)
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected %v, got %v", wantErr, err)
	}
	if client.calls != 1 {
		t.Fatalf("expected 1 call, got %d", client.calls)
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
	cancel()
	client := &stubValidateRequester{
		responses: []*http.Response{
			makeResponse(http.StatusTooManyRequests, "1", `{"error":"rate limited"}`),
		},
	}

	_, err := doValidateRequest(ctx, client, []byte(`{}`), "dash.dashboard.sql", sleepWithContext)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if client.calls != 1 {
		t.Fatalf("expected 1 call, got %d", client.calls)
	}
}

func TestParseRetryAfter(t *testing.T) {
	if got := parseRetryAfter("5", 0); got != 5*time.Second {
		t.Errorf("expected 5s, got %v", got)
	}
	if got := parseRetryAfter(" 5 ", 0); got != 5*time.Second {
		t.Errorf("expected 5s for padded header, got %v", got)
	}
	if got := parseRetryAfter("120", 0); got != maxValidateRetryAfter {
		t.Errorf("expected capped %v, got %v", maxValidateRetryAfter, got)
	}
	// Huge integers that would overflow time.Duration(secs)*time.Second must clamp safely
	for _, huge := range []string{"9223372037", "18446744074", "9223372036854775807"} {
		if got := parseRetryAfter(huge, 0); got != maxValidateRetryAfter {
			t.Errorf("parseRetryAfter(%q): expected %v, got %v", huge, maxValidateRetryAfter, got)
		}
	}
	// Zero, negative, empty, invalid fall back to bounded exponential backoff
	if got := parseRetryAfter("0", 1); got != 2*time.Second {
		t.Errorf("expected 2s fallback for 0, got %v", got)
	}
	if got := parseRetryAfter("-5", 1); got != 2*time.Second {
		t.Errorf("expected 2s fallback for -5, got %v", got)
	}
	if got := parseRetryAfter("", 0); got != 1*time.Second {
		t.Errorf("expected 1s fallback, got %v", got)
	}
	if got := parseRetryAfter("invalid", 2); got != 4*time.Second {
		t.Errorf("expected 4s exponential backoff, got %v", got)
	}
	// Negative and large attempt counts must not panic or overflow
	if got := parseRetryAfter("", -3); got != 1*time.Second {
		t.Errorf("expected 1s for negative attempt, got %v", got)
	}
	for _, largeAttempt := range []int{6, 34, 64, 100} {
		if got := parseRetryAfter("", largeAttempt); got != maxValidateRetryAfter {
			t.Errorf("parseRetryAfter('', %d): expected %v, got %v", largeAttempt, maxValidateRetryAfter, got)
		}
	}
	// HTTP-date: future, far-future (clamped), and past (falls back to backoff)
	futureDate := time.Now().Add(20 * time.Second).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(futureDate, 0); got < 15*time.Second || got > 21*time.Second {
		t.Errorf("expected ~20s from HTTP-date, got %v", got)
	}
	farFutureDate := time.Now().Add(5 * time.Minute).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(farFutureDate, 0); got != maxValidateRetryAfter {
		t.Errorf("expected capped %v for far-future HTTP-date, got %v", maxValidateRetryAfter, got)
	}
	pastDate := time.Now().Add(-10 * time.Second).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(pastDate, 1); got != 2*time.Second {
		t.Errorf("expected 2s fallback for past HTTP-date, got %v", got)
	}
}
