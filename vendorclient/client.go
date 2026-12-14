// Package vendorclient provides an origin-guarded, redirect-refusing HTTP
// client with bearer authentication, x-request-id propagation, and a
// configurable retry/backoff policy for upstream vendor APIs.
package vendorclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Helms-AI/mcp-kit-go/guards"
)

const (
	// DefaultTimeout is the per-attempt HTTP timeout when Config.Timeout is zero.
	DefaultTimeout = 30 * time.Second
	// DefaultMaxRetries is the default number of retries on transient failures.
	DefaultMaxRetries = 2
	// DefaultBaseBackoff is the initial exponential backoff delay.
	DefaultBaseBackoff = 200 * time.Millisecond
	// DefaultMaxBackoff caps exponential backoff and Retry-After waits.
	DefaultMaxBackoff = 5 * time.Second
)

var (
	// ErrDisallowedOrigin is returned when a request targets an origin outside
	// BaseURL and AllowedOrigins.
	ErrDisallowedOrigin = errors.New("vendorclient: target origin is not allowed")
	// ErrRedirectRefused is returned whenever a vendor endpoint replies with an
	// HTTP redirect, preventing bearer token leakage to untrusted hosts.
	ErrRedirectRefused = errors.New("vendorclient: redirects are refused")
)

// TokenSource returns a bearer token for the current request context.
type TokenSource func(ctx context.Context) (string, error)

// StaticToken returns a TokenSource that always yields token.
func StaticToken(token string) TokenSource {
	return func(_ context.Context) (string, error) {
		if strings.TrimSpace(token) == "" {
			return "", errors.New("vendorclient: empty auth token")
		}
		return token, nil
	}
}

// TokenKey returns a 32-character SHA-256 hex digest of token suitable for
// rate-limit bucket or cache keys without ever exposing the raw secret.
func TokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])[:32]
}

// RetryPolicy configures transient retry behavior.
type RetryPolicy struct {
	MaxRetries       int
	BaseBackoff      time.Duration
	MaxBackoff       time.Duration
	RetryRateLimited bool
	RetryableStatus  func(method string, status int) bool
}

// Config configures a VendorClient.
type Config struct {
	VendorLabel    string
	BaseURL        string
	AllowedOrigins []string
	Auth           TokenSource
	AuthHeaders    func(token string) map[string]string
	DefaultHeaders map[string]string
	HTTPClient     *http.Client
	Timeout        time.Duration
	Retry          RetryPolicy
	Sleep          func(ctx context.Context, d time.Duration) error
}

// Request describes one vendor HTTP request.
type Request struct {
	Method    string
	PathOrURL string
	Query     url.Values
	Headers   map[string]string
	Body      any
	RequestID string
}

// Response is a typed 2xx response from a vendor API.
type Response[T any] struct {
	Data    T
	Status  int
	Headers http.Header
}

// HTTPError represents a final non-2xx vendor HTTP response.
type HTTPError struct {
	Vendor string
	Method string
	URL    string
	Status int
	Body   string
}

// Error implements the error interface.
func (e *HTTPError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("%s %s %s failed with HTTP %d: %s", e.Vendor, e.Method, e.URL, e.Status, e.Body)
	}
	return fmt.Sprintf("%s %s %s failed with HTTP %d", e.Vendor, e.Method, e.URL, e.Status)
}

// Client is an origin-guarded HTTP client for a single vendor.
type Client struct {
	vendorLabel    string
	baseURL        *url.URL
	allowedOrigins map[string]struct{}
	auth           TokenSource
	authHeaders    func(token string) map[string]string
	defaultHeaders map[string]string
	httpClient     *http.Client
	timeout        time.Duration
	retry          RetryPolicy
	sleep          func(ctx context.Context, d time.Duration) error
}

// New constructs a validated Client.
func New(cfg Config) (*Client, error) {
	base, err := parseOriginURL(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("vendorclient: invalid BaseURL %q: %w", cfg.BaseURL, err)
	}

	label := strings.TrimSpace(cfg.VendorLabel)
	if label == "" {
		label = base.Host
	}

	allowed := map[string]struct{}{
		originOf(base): {},
	}
	for _, raw := range cfg.AllowedOrigins {
		u, err := parseOriginURL(raw)
		if err != nil {
			return nil, fmt.Errorf("vendorclient: invalid allowed origin %q: %w", raw, err)
		}
		allowed[originOf(u)] = struct{}{}
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	baseClient := cfg.HTTPClient
	if baseClient == nil {
		baseClient = &http.Client{}
	}
	// Clone the http.Client so we always enforce CheckRedirect without mutating
	// the caller's client.
	cloned := *baseClient
	cloned.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return ErrRedirectRefused
	}

	retry := cfg.Retry
	if retry.MaxRetries < 0 {
		retry.MaxRetries = 0
	}
	if retry.BaseBackoff <= 0 {
		retry.BaseBackoff = DefaultBaseBackoff
	}
	if retry.MaxBackoff <= 0 {
		retry.MaxBackoff = DefaultMaxBackoff
	}
	if retry.RetryableStatus == nil {
		retry.RetryableStatus = defaultRetryableStatus(retry.RetryRateLimited)
	}

	authHeaders := cfg.AuthHeaders
	if authHeaders == nil {
		authHeaders = func(token string) map[string]string {
			return map[string]string{"Authorization": "Bearer " + token}
		}
	}

	sleep := cfg.Sleep
	if sleep == nil {
		sleep = defaultSleep
	}

	defaults := make(map[string]string, len(cfg.DefaultHeaders))
	for k, v := range cfg.DefaultHeaders {
		defaults[k] = v
	}

	return &Client{
		vendorLabel:    label,
		baseURL:        base,
		allowedOrigins: allowed,
		auth:           cfg.Auth,
		authHeaders:    authHeaders,
		defaultHeaders: defaults,
		httpClient:     &cloned,
		timeout:        timeout,
		retry:          retry,
		sleep:          sleep,
	}, nil
}

// ResolveURL resolves pathOrURL against BaseURL and verifies its origin is
// present in the Client's allow-list.
func (c *Client) ResolveURL(pathOrURL string, query url.Values) (string, error) {
	ref, err := url.Parse(strings.TrimSpace(pathOrURL))
	if err != nil {
		return "", fmt.Errorf("vendorclient: invalid path/url %q: %w", pathOrURL, err)
	}
	resolved := c.baseURL.ResolveReference(ref)
	if _, ok := c.allowedOrigins[originOf(resolved)]; !ok {
		return "", fmt.Errorf("%w: %s", ErrDisallowedOrigin, originOf(resolved))
	}
	if len(query) > 0 {
		merged := resolved.Query()
		for k, vals := range query {
			for _, v := range vals {
				merged.Add(k, v)
			}
		}
		resolved.RawQuery = merged.Encode()
	}
	return resolved.String(), nil
}

// DoJSON executes req with origin checking, bearer auth, x-request-id
// propagation, and retry/backoff, decoding a JSON 2xx response into T.
func DoJSON[T any](ctx context.Context, c *Client, req Request) (Response[T], error) {
	var zero Response[T]
	if c == nil {
		return zero, errors.New("vendorclient: client is nil")
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}

	targetURL, err := c.ResolveURL(req.PathOrURL, req.Query)
	if err != nil {
		return zero, err
	}

	var bodyBytes []byte
	if req.Body != nil && method != http.MethodGet && method != http.MethodHead {
		bodyBytes, err = json.Marshal(req.Body)
		if err != nil {
			return zero, fmt.Errorf("vendorclient: marshal request body: %w", err)
		}
	}

	var token string
	if c.auth != nil {
		token, err = c.auth(ctx)
		if err != nil {
			return zero, fmt.Errorf("vendorclient: auth token: %w", err)
		}
	}

	requestID := strings.TrimSpace(req.RequestID)
	if requestID == "" {
		requestID = guards.NewRequestID()
	}

	maxAttempts := c.retry.MaxRetries + 1
	var lastErr error

	for attempt := 0; attempt < maxAttempts; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, c.timeout)
		var bodyReader io.Reader
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}

		httpReq, err := http.NewRequestWithContext(attemptCtx, method, targetURL, bodyReader)
		if err != nil {
			cancel()
			return zero, fmt.Errorf("vendorclient: build request: %w", err)
		}

		httpReq.Header.Set("Accept", "application/json")
		if len(bodyBytes) > 0 {
			httpReq.Header.Set("Content-Type", "application/json")
		}
		for k, v := range c.defaultHeaders {
			httpReq.Header.Set(k, v)
		}
		if token != "" {
			for k, v := range c.authHeaders(token) {
				httpReq.Header.Set(k, v)
			}
		}
		for k, v := range req.Headers {
			httpReq.Header.Set(k, v)
		}
		httpReq.Header.Set(guards.RequestIDHeader, requestID)

		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			cancel()
			if errors.Is(err, ErrRedirectRefused) {
				return zero, ErrRedirectRefused
			}
			lastErr = err
			if attempt+1 < maxAttempts && ctx.Err() == nil && isIdempotentMethod(method) {
				if sleepErr := c.sleep(ctx, c.backoffDuration(attempt, "")); sleepErr != nil {
					return zero, sleepErr
				}
				continue
			}
			return zero, lastErr
		}

		rawBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			return zero, fmt.Errorf("vendorclient: read response body: %w", readErr)
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			var parsed T
			if len(bytes.TrimSpace(rawBody)) > 0 {
				if err := json.Unmarshal(rawBody, &parsed); err != nil {
					return zero, fmt.Errorf("vendorclient: decode response JSON: %w", err)
				}
			}
			return Response[T]{
				Data:    parsed,
				Status:  resp.StatusCode,
				Headers: resp.Header.Clone(),
			}, nil
		}

		httpErr := &HTTPError{
			Vendor: c.vendorLabel,
			Method: method,
			URL:    targetURL,
			Status: resp.StatusCode,
			Body:   strings.TrimSpace(string(rawBody)),
		}
		lastErr = httpErr

		if attempt+1 < maxAttempts && c.retry.RetryableStatus(method, resp.StatusCode) {
			delay := c.backoffDuration(attempt, resp.Header.Get("Retry-After"))
			if sleepErr := c.sleep(ctx, delay); sleepErr != nil {
				return zero, sleepErr
			}
			continue
		}
		return zero, httpErr
	}

	return zero, lastErr
}

func (c *Client) backoffDuration(attempt int, retryAfter string) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && secs > 0 {
		d := time.Duration(secs) * time.Second
		if d > c.retry.MaxBackoff {
			return c.retry.MaxBackoff
		}
		return d
	}
	d := c.retry.BaseBackoff << attempt
	if d > c.retry.MaxBackoff {
		return c.retry.MaxBackoff
	}
	return d
}

func defaultRetryableStatus(retryRateLimited bool) func(method string, status int) bool {
	return func(method string, status int) bool {
		if status == http.StatusTooManyRequests {
			return retryRateLimited
		}
		if !isIdempotentMethod(method) {
			return false
		}
		return status == http.StatusBadGateway ||
			status == http.StatusServiceUnavailable ||
			status == http.StatusGatewayTimeout
	}
}

func isIdempotentMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete:
		return true
	default:
		return false
	}
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func parseOriginURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("missing host")
	}
	return u, nil
}

func originOf(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}
