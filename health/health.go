// Package health provides Kubernetes-compatible /healthz (liveness) and
// /readyz (readiness) HTTP handlers with parallel pluggable checks and
// per-probe timeouts.
package health

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultReadinessTimeout is the default deadline applied to /readyz probes.
const DefaultReadinessTimeout = 2 * time.Second

// CheckResult is the outcome of a single ReadinessCheck.
type CheckResult struct {
	OK     bool
	Detail string
}

// ReadinessCheck evaluates one local readiness condition (e.g. required config
// or secret availability). Checks run on every probe and must be cheap.
type ReadinessCheck func(ctx context.Context) CheckResult

// LivenessReport is the JSON response body returned by /healthz.
type LivenessReport struct {
	Status string `json:"status"`
}

// ReadinessReport is the JSON response body returned by /readyz.
// Failure details are intentionally omitted from the HTTP response body to
// avoid leaking internal config details over unauthenticated health endpoints.
type ReadinessReport struct {
	Ready  bool              `json:"ready"`
	Checks map[string]string `json:"checks"`
}

// StatusTransitionFunc is invoked when a named readiness check transitions
// between passing and failing (never on every steady-state probe).
type StatusTransitionFunc func(name string, ok bool, detail string)

// Config configures a health Handler.
type Config struct {
	Checks       map[string]ReadinessCheck
	Timeout      time.Duration
	OnTransition StatusTransitionFunc
}

// Handler serves /healthz and /readyz endpoints.
type Handler struct {
	checks       map[string]ReadinessCheck
	timeout      time.Duration
	onTransition StatusTransitionFunc

	mu        sync.Mutex
	lastState map[string]bool
	mux       *http.ServeMux
}

// NewHandler constructs a health Handler with the given Config.
func NewHandler(cfg Config) *Handler {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultReadinessTimeout
	}
	copied := make(map[string]ReadinessCheck, len(cfg.Checks))
	for name, fn := range cfg.Checks {
		if fn != nil {
			copied[name] = fn
		}
	}
	h := &Handler{
		checks:       copied,
		timeout:      timeout,
		onTransition: cfg.OnTransition,
		lastState:    make(map[string]bool, len(copied)),
		mux:          http.NewServeMux(),
	}
	h.mux.HandleFunc("/healthz", h.ServeHealthz)
	h.mux.HandleFunc("/readyz", h.ServeReadyz)
	return h
}

// ServeHTTP dispatches /healthz and /readyz.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

// ServeHealthz always answers 200 OK with {"status":"ok"}.
func (h *Handler) ServeHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, LivenessReport{Status: "ok"})
}

// ServeReadyz runs all registered checks in parallel and answers 200 OK when
// every check passes or 503 Service Unavailable when any check fails or times out.
func (h *Handler) ServeReadyz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	report := h.Evaluate(r.Context())
	status := http.StatusOK
	if !report.Ready {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, report)
}

// Evaluate runs all registered readiness checks in parallel under h.timeout.
func (h *Handler) Evaluate(ctx context.Context) ReadinessReport {
	report := ReadinessReport{
		Ready:  true,
		Checks: make(map[string]string, len(h.checks)),
	}
	if len(h.checks) == 0 {
		return report
	}

	probeCtx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()

	names := make([]string, 0, len(h.checks))
	for name := range h.checks {
		names = append(names, name)
	}
	sort.Strings(names)

	results := make([]CheckResult, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		fn := h.checks[name]
		wg.Add(1)
		go func(idx int, check ReadinessCheck) {
			defer wg.Done()
			results[idx] = runCheck(probeCtx, check, h.timeout)
		}(i, fn)
	}
	wg.Wait()

	for i, name := range names {
		res := results[i]
		if res.OK {
			report.Checks[name] = "ok"
		} else {
			report.Checks[name] = "fail"
			report.Ready = false
		}
		h.recordTransition(name, res.OK, res.Detail)
	}
	return report
}

func (h *Handler) recordTransition(name string, ok bool, detail string) {
	h.mu.Lock()
	prev, seen := h.lastState[name]
	h.lastState[name] = ok
	h.mu.Unlock()

	if h.onTransition == nil {
		return
	}
	if !ok && (!seen || prev) {
		h.onTransition(name, false, detail)
	} else if ok && seen && !prev {
		h.onTransition(name, true, detail)
	}
}

func runCheck(ctx context.Context, check ReadinessCheck, timeout time.Duration) CheckResult {
	done := make(chan CheckResult, 1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				done <- CheckResult{OK: false, Detail: fmt.Sprintf("panic: %v", rec)}
			}
		}()
		done <- check(ctx)
	}()

	select {
	case res := <-done:
		return res
	case <-ctx.Done():
		return CheckResult{
			OK:     false,
			Detail: fmt.Sprintf("did not answer within %s", timeout),
		}
	}
}

// RequireEnv returns a ReadinessCheck that passes when every named environment
// variable is set and non-blank.
func RequireEnv(names ...string) ReadinessCheck {
	return RequireEnvLookup(os.Getenv, names...)
}

// RequireEnvLookup is like RequireEnv with an injectable env lookup function.
func RequireEnvLookup(getenv func(string) string, names ...string) ReadinessCheck {
	copied := append([]string(nil), names...)
	if getenv == nil {
		getenv = os.Getenv
	}
	return func(_ context.Context) CheckResult {
		var missing []string
		for _, name := range copied {
			if strings.TrimSpace(getenv(name)) == "" {
				missing = append(missing, name)
			}
		}
		if len(missing) == 0 {
			return CheckResult{OK: true}
		}
		return CheckResult{
			OK:     false,
			Detail: "not set: " + strings.Join(missing, ", "),
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
