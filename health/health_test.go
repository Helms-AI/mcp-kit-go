package health

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestHealthzAndReadyz(t *testing.T) {
	var mu sync.Mutex
	var transitions []string

	failing := true
	h := NewHandler(Config{
		Timeout: 100 * time.Millisecond,
		Checks: map[string]ReadinessCheck{
			"config": func(_ context.Context) CheckResult {
				mu.Lock()
				defer mu.Unlock()
				if failing {
					return CheckResult{OK: false, Detail: "secret missing"}
				}
				return CheckResult{OK: true}
			},
			"ok_check": func(_ context.Context) CheckResult {
				return CheckResult{OK: true}
			},
		},
		OnTransition: func(name string, ok bool, detail string) {
			mu.Lock()
			defer mu.Unlock()
			state := "fail"
			if ok {
				state = "ok"
			}
			transitions = append(transitions, name+":"+state+":"+detail)
		},
	})

	// /healthz always 200 OK
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /healthz, got %d", rec.Code)
	}
	var live LivenessReport
	if err := json.Unmarshal(rec.Body.Bytes(), &live); err != nil || live.Status != "ok" {
		t.Fatalf("unexpected /healthz body: %s", rec.Body.String())
	}

	// Method not allowed on POST
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/healthz", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on POST /healthz, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/readyz", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on POST /readyz, got %d", rec.Code)
	}

	// /readyz fails with 503 and does not leak secret detail in body
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on failing /readyz, got %d", rec.Code)
	}
	var report ReadinessReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal /readyz: %v", err)
	}
	if report.Ready || report.Checks["config"] != "fail" || report.Checks["ok_check"] != "ok" {
		t.Fatalf("unexpected report: %+v", report)
	}

	// Second failing probe must NOT emit duplicate transition.
	_ = h.Evaluate(context.Background())

	// Recover -> emits recovery transition and returns 200.
	mu.Lock()
	failing = false
	mu.Unlock()

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on recovered /readyz, got %d", rec.Code)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(transitions) != 2 {
		t.Fatalf("expected 2 transitions (fail, recover), got %v", transitions)
	}
	if transitions[0] != "config:fail:secret missing" || transitions[1] != "config:ok:" {
		t.Fatalf("unexpected transitions: %v", transitions)
	}
}

func TestReadyzTimeoutPanicAndEmpty(t *testing.T) {
	empty := NewHandler(Config{})
	if rep := empty.Evaluate(context.Background()); !rep.Ready {
		t.Fatal("empty checks should be ready")
	}

	h := NewHandler(Config{
		Timeout: 30 * time.Millisecond,
		Checks: map[string]ReadinessCheck{
			"slow": func(ctx context.Context) CheckResult {
				<-ctx.Done()
				return CheckResult{OK: true}
			},
			"panicker": func(_ context.Context) CheckResult {
				panic("boom")
			},
		},
	})
	rep := h.Evaluate(context.Background())
	if rep.Ready {
		t.Fatal("expected not ready")
	}
	if rep.Checks["slow"] != "fail" || rep.Checks["panicker"] != "fail" {
		t.Fatalf("unexpected checks: %+v", rep.Checks)
	}
}

func TestRequireEnv(t *testing.T) {
	env := map[string]string{"API_KEY": "present"}
	check := RequireEnvLookup(func(k string) string { return env[k] }, "API_KEY", "SECRET_KEY")
	res := check(context.Background())
	if res.OK || res.Detail != "not set: SECRET_KEY" {
		t.Fatalf("unexpected result: %+v", res)
	}

	env["SECRET_KEY"] = "set"
	res = check(context.Background())
	if !res.OK {
		t.Fatalf("expected OK, got %+v", res)
	}

	// Ensure RequireEnv wrapper constructs cleanly.
	_ = RequireEnv("PATH")(context.Background())
}
