package guards

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestReadOnlyHeader(t *testing.T) {
	if IsReadOnlyRequest(nil) {
		t.Fatal("nil header must not be read-only")
	}
	for _, val := range []string{"1", "true", "TRUE", " yes ", "Yes"} {
		h := http.Header{}
		h.Set(ReadOnlyHeader, val)
		if !IsReadOnlyRequest(h) {
			t.Fatalf("expected %q to be read-only", val)
		}
	}
	for _, val := range []string{"", "0", "false", "no"} {
		h := http.Header{}
		h.Set(ReadOnlyHeader, val)
		if IsReadOnlyRequest(h) {
			t.Fatalf("expected %q not to be read-only", val)
		}
	}
}

func TestRequestIDHelpers(t *testing.T) {
	if got := RequestIDFromHeader(nil); got != "" {
		t.Fatalf("expected empty request ID for nil header, got %q", got)
	}

	id := EnsureRequestID(nil)
	if len(id) != 32 {
		t.Fatalf("expected 32-char hex ID, got %q", id)
	}

	h := http.Header{}
	gen := EnsureRequestID(h)
	if h.Get(RequestIDHeader) != gen {
		t.Fatalf("expected header to be populated with %q, got %q", gen, h.Get(RequestIDHeader))
	}

	h.Set(RequestIDHeader, "  trace-abc  ")
	if got := EnsureRequestID(h); got != "trace-abc" {
		t.Fatalf("expected existing trimmed ID, got %q", got)
	}
}

func TestAssertNotInKubernetes(t *testing.T) {
	if err := AssertNotInKubernetesEnv(false, func(string) string { return "10.0.0.1" }); err != nil {
		t.Fatalf("non-file store should be allowed in K8s: %v", err)
	}
	if err := AssertNotInKubernetesEnv(true, func(string) string { return "" }); err != nil {
		t.Fatalf("file store outside K8s should be allowed: %v", err)
	}
	err := AssertNotInKubernetesEnv(true, func(k string) string {
		if k == "KUBERNETES_SERVICE_HOST" {
			return "10.96.0.1"
		}
		return ""
	})
	if !errors.Is(err, ErrFileStoreInKubernetes) {
		t.Fatalf("expected ErrFileStoreInKubernetes, got %v", err)
	}
	err = AssertNotInKubernetesEnv(true, func(k string) string {
		if k == "KUBERNETES_PORT" {
			return "tcp://10.96.0.1:443"
		}
		return ""
	})
	if !errors.Is(err, ErrFileStoreInKubernetes) {
		t.Fatalf("expected ErrFileStoreInKubernetes via KUBERNETES_PORT, got %v", err)
	}
	if err := AssertNotInKubernetes(false); err != nil {
		t.Fatalf("AssertNotInKubernetes(false) failed: %v", err)
	}
}

func TestValidateToolInvariants(t *testing.T) {
	valid := []ToolDescriptor{
		{
			Name:        "demo_list",
			Description: "List items.",
			Write:       false,
			CLIPath:     []string{"list"},
		},
		{
			Name:        "demo_create",
			Description: "[WRITE] Create an item.",
			Write:       true,
			CLIPath:     []string{"create"},
		},
	}
	if err := ValidateToolInvariants("demo", valid); err != nil {
		t.Fatalf("expected valid specs to pass, got %v", err)
	}

	bad := []ToolDescriptor{
		{Name: "", Description: "x", CLIPath: []string{"a"}},
		{Name: "BadName", Description: "", Write: false},
		{Name: "other_write", Description: "Mutates without tag", Write: true, CLIPath: []string{"w"}},
		{Name: "demo_read_tagged", Description: "[WRITE] Actually read", Write: false, CLIPath: []string{"r"}},
		{Name: "demo_list", Description: "Dup 1", CLIPath: []string{"l1"}},
		{Name: "demo_list", Description: "Dup 2", CLIPath: []string{"l2"}},
	}
	err := ValidateToolInvariants("demo", bad)
	if !errors.Is(err, ErrInvariantViolation) {
		t.Fatalf("expected ErrInvariantViolation, got %v", err)
	}
	msg := err.Error()
	for _, code := range []string{
		"empty_name",
		"invalid_name",
		"missing_prefix",
		"empty_description",
		"missing_write_prefix",
		"unexpected_write_prefix",
		"missing_cli_path",
		"duplicate_name",
	} {
		if !strings.Contains(msg, code) {
			t.Errorf("expected violation code %q in %q", code, msg)
		}
	}
}
