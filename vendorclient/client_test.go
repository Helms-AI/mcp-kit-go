package vendorclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Helms-AI/mcp-kit-go/guards"
)

type samplePayload struct {
	OK   bool   `json:"ok"`
	Name string `json:"name,omitempty"`
}

func TestNewValidationAndTokenKey(t *testing.T) {
	if _, err := New(Config{BaseURL: "ftp://example.com"}); err == nil {
		t.Fatal("expected error for unsupported scheme")
	}
	if _, err := New(Config{BaseURL: "https://"}); err == nil {
		t.Fatal("expected error for missing host")
	}
	if _, err := New(Config{BaseURL: "https://api.example.com", AllowedOrigins: []string{"://bad"}}); err == nil {
		t.Fatal("expected error for invalid allowed origin")
	}
	if _, err := StaticToken("   ")(context.Background()); err == nil {
		t.Fatal("expected error for blank static token")
	}
	k1 := TokenKey("secret-a")
	k2 := TokenKey("secret-a")
	k3 := TokenKey("secret-b")
	if len(k1) != 32 || k1 != k2 || k1 == k3 {
		t.Fatalf("unexpected TokenKey values: %q %q %q", k1, k2, k3)
	}
}

func TestDoJSONSuccessOriginGuardAndRedirectRefusal(t *testing.T) {
	var seenAuth, seenReqID, seenCustom, seenQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "https://evil.example.com/steal", http.StatusFound)
			return
		case "/badjson":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{not-json"))
			return
		case "/items":
			seenAuth = r.Header.Get("Authorization")
			seenReqID = r.Header.Get(guards.RequestIDHeader)
			seenCustom = r.Header.Get("X-Vendor-Version")
			seenQuery = r.URL.Query().Get("limit")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(samplePayload{OK: true, Name: "item-1"})
			return
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("missing"))
		}
	}))
	defer srv.Close()

	c, err := New(Config{
		VendorLabel:    "DemoVendor",
		BaseURL:        srv.URL,
		Auth:           StaticToken("tok-123"),
		DefaultHeaders: map[string]string{"X-Vendor-Version": "2026-01"},
		Sleep:          func(_ context.Context, _ time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	// Nil client guard
	if _, err := DoJSON[samplePayload](context.Background(), nil, Request{PathOrURL: "/items"}); err == nil {
		t.Fatal("expected error for nil client")
	}

	// Success with query + headers + request id
	res, err := DoJSON[samplePayload](context.Background(), c, Request{
		Method:    http.MethodPost,
		PathOrURL: "/items",
		Query:     url.Values{"limit": {"5"}},
		Headers:   map[string]string{"X-Extra": "1"},
		Body:      map[string]string{"title": "hello"},
		RequestID: "req-xyz",
	})
	if err != nil {
		t.Fatalf("DoJSON failed: %v", err)
	}
	if !res.Data.OK || res.Data.Name != "item-1" || res.Status != http.StatusOK {
		t.Fatalf("unexpected response: %+v", res)
	}
	if seenAuth != "Bearer tok-123" || seenReqID != "req-xyz" || seenCustom != "2026-01" || seenQuery != "5" {
		t.Fatalf("unexpected headers/query: auth=%q reqID=%q custom=%q query=%q", seenAuth, seenReqID, seenCustom, seenQuery)
	}

	// Origin guard blocks other origins
	if _, err := DoJSON[samplePayload](context.Background(), c, Request{
		PathOrURL: "https://other.example.com/items",
	}); !errors.Is(err, ErrDisallowedOrigin) {
		t.Fatalf("expected ErrDisallowedOrigin, got %v", err)
	}

	// Redirect refusal prevents token leakage
	if _, err := DoJSON[samplePayload](context.Background(), c, Request{
		PathOrURL: "/redirect",
	}); !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("expected ErrRedirectRefused, got %v", err)
	}

	// Invalid JSON decode error
	if _, err := DoJSON[samplePayload](context.Background(), c, Request{
		PathOrURL: "/badjson",
	}); err == nil {
		t.Fatal("expected JSON decode error")
	}

	// Non-retryable 404 returns *HTTPError
	_, err = DoJSON[samplePayload](context.Background(), c, Request{PathOrURL: "/nope"})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusNotFound || httpErr.Vendor != "DemoVendor" {
		t.Fatalf("expected 404 HTTPError, got %v", err)
	}
	if httpErr.Error() == "" {
		t.Fatal("expected non-empty HTTPError.Error()")
	}
}

func TestDoJSONRetryAndRateLimit(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if n == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(samplePayload{OK: true, Name: "recovered"})
	}))
	defer srv.Close()

	var slept []time.Duration
	c, err := New(Config{
		BaseURL: srv.URL,
		Retry: RetryPolicy{
			MaxRetries:       2,
			BaseBackoff:      10 * time.Millisecond,
			MaxBackoff:       50 * time.Millisecond,
			RetryRateLimited: true,
		},
		Sleep: func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	res, err := DoJSON[samplePayload](context.Background(), c, Request{
		Method:    http.MethodGet,
		PathOrURL: "/retry",
	})
	if err != nil {
		t.Fatalf("expected retry recovery, got %v", err)
	}
	if !res.Data.OK || res.Data.Name != "recovered" {
		t.Fatalf("unexpected response: %+v", res)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts.Load())
	}
	// First Retry-After: 1s was capped at MaxBackoff (50ms).
	if len(slept) != 2 || slept[0] != 50*time.Millisecond || slept[1] != 20*time.Millisecond {
		t.Fatalf("unexpected sleep durations: %v", slept)
	}

	// Non-idempotent POST should NOT retry on 503.
	var postAttempts atomic.Int32
	srvPost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		postAttempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srvPost.Close()

	c2, err := New(Config{
		BaseURL: srvPost.URL,
		Retry:   RetryPolicy{MaxRetries: 2},
		Sleep:   func(_ context.Context, _ time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	if _, err := DoJSON[samplePayload](context.Background(), c2, Request{
		Method:    http.MethodPost,
		PathOrURL: "/create",
	}); err == nil {
		t.Fatal("expected 503 error on POST")
	}
	if postAttempts.Load() != 1 {
		t.Fatalf("expected POST not to retry 503, got %d attempts", postAttempts.Load())
	}

	// Verify defaultSleep and empty-body HTTPError formatting.
	if err := defaultSleep(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("defaultSleep failed: %v", err)
	}
	ctxCancel, cancel := context.WithCancel(context.Background())
	cancel()
	if err := defaultSleep(ctxCancel, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from defaultSleep, got %v", err)
	}
	emptyErr := &HTTPError{Vendor: "V", Method: "GET", URL: "https://example.com", Status: 500}
	if emptyErr.Error() != "V GET https://example.com failed with HTTP 500" {
		t.Fatalf("unexpected HTTPError.Error(): %q", emptyErr.Error())
	}
}
