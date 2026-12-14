// Package guards enforces Helms AI MCP Kit runtime invariants:
// read-only request headers, request IDs, Kubernetes file-store protection,
// and tool naming / [WRITE] description prefix validation.
package guards

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
)

const (
	// ReadOnlyHeader is the HTTP header that forces read-only execution mode.
	ReadOnlyHeader = "x-mcp-read-only"
	// RequestIDHeader is the HTTP header carrying a correlation request ID.
	RequestIDHeader = "x-request-id"
	// WriteDescriptionPrefix must prefix every mutating tool's description.
	WriteDescriptionPrefix = "[WRITE]"
)

var (
	// ErrFileStoreInKubernetes is returned when a local file-backed store is
	// initialized inside a Kubernetes pod.
	ErrFileStoreInKubernetes = errors.New("file-backed state store is not permitted inside Kubernetes; configure an external store")
	// ErrInvariantViolation is wrapped when tool invariant validation fails.
	ErrInvariantViolation = errors.New("tool invariant violation")

	snakeToolRe = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
)

// IsReadOnlyRequest reports whether h requests read-only mode via ReadOnlyHeader.
func IsReadOnlyRequest(h http.Header) bool {
	if h == nil {
		return false
	}
	v := strings.TrimSpace(strings.ToLower(h.Get(ReadOnlyHeader)))
	return v == "1" || v == "true" || v == "yes"
}

// RequestIDFromHeader returns the trimmed RequestIDHeader value, or "".
func RequestIDFromHeader(h http.Header) string {
	if h == nil {
		return ""
	}
	return strings.TrimSpace(h.Get(RequestIDHeader))
}

// EnsureRequestID returns the existing RequestIDHeader value or generates a
// new 128-bit random hex ID. If h is non-nil and had no ID, it sets the header.
func EnsureRequestID(h http.Header) string {
	if id := RequestIDFromHeader(h); id != "" {
		return id
	}
	id := NewRequestID()
	if h != nil {
		h.Set(RequestIDHeader, id)
	}
	return id
}

// NewRequestID generates a 32-character lowercase hex correlation ID.
func NewRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("guards: rand.Read failed: %v", err))
	}
	return hex.EncodeToString(b[:])
}

// AssertNotInKubernetes refuses local file-backed stores when running inside a
// Kubernetes cluster (detected via KUBERNETES_SERVICE_HOST or KUBERNETES_PORT).
func AssertNotInKubernetes(isFileStore bool) error {
	return AssertNotInKubernetesEnv(isFileStore, os.Getenv)
}

// AssertNotInKubernetesEnv is like AssertNotInKubernetes with an injectable
// environment lookup function for deterministic testing.
func AssertNotInKubernetesEnv(isFileStore bool, getenv func(string) string) error {
	if !isFileStore {
		return nil
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if strings.TrimSpace(getenv("KUBERNETES_SERVICE_HOST")) != "" ||
		strings.TrimSpace(getenv("KUBERNETES_PORT")) != "" {
		return ErrFileStoreInKubernetes
	}
	return nil
}

// ToolDescriptor captures the metadata validated by ValidateToolInvariants.
type ToolDescriptor struct {
	Name                string
	Description         string
	ReadOnlyDescription string
	Write               bool
	CLIPath             []string
}

// InvariantViolation describes a single rule violation for a tool.
type InvariantViolation struct {
	Tool    string
	Code    string
	Message string
}

// Error formats the violation as a readable diagnostic string.
func (v InvariantViolation) Error() string {
	return fmt.Sprintf("%s [%s]: %s", v.Tool, v.Code, v.Message)
}

// ValidateToolInvariants checks that every MCP tool satisfies Helms AI MCP Kit
// invariants:
//   - unique, lowercase snake_case name
//   - starts with "<prefix>_" when prefix is non-empty
//   - non-empty description
//   - Write tools MUST start with "[WRITE]"
//   - Read-only tools MUST NOT start with "[WRITE]"
//   - non-empty CLIPath (dual CLI+MCP parity)
func ValidateToolInvariants(prefix string, specs []ToolDescriptor) error {
	var violations []InvariantViolation
	seen := make(map[string]struct{}, len(specs))
	wantPrefix := ""
	if trimmed := strings.TrimSpace(prefix); trimmed != "" {
		wantPrefix = strings.TrimSuffix(trimmed, "_") + "_"
	}

	for _, spec := range specs {
		name := strings.TrimSpace(spec.Name)
		if name == "" {
			violations = append(violations, InvariantViolation{
				Tool:    "<empty>",
				Code:    "empty_name",
				Message: "tool name must not be empty",
			})
			continue
		}
		if _, dup := seen[name]; dup {
			violations = append(violations, InvariantViolation{
				Tool:    name,
				Code:    "duplicate_name",
				Message: "tool name is registered more than once",
			})
		}
		seen[name] = struct{}{}

		if !snakeToolRe.MatchString(name) {
			violations = append(violations, InvariantViolation{
				Tool:    name,
				Code:    "invalid_name",
				Message: "tool name must be lowercase snake_case",
			})
		}
		if wantPrefix != "" && !strings.HasPrefix(name, wantPrefix) {
			violations = append(violations, InvariantViolation{
				Tool:    name,
				Code:    "missing_prefix",
				Message: fmt.Sprintf("tool name must start with %q", wantPrefix),
			})
		}

		desc := strings.TrimSpace(spec.Description)
		if desc == "" {
			violations = append(violations, InvariantViolation{
				Tool:    name,
				Code:    "empty_description",
				Message: "tool description must not be empty",
			})
		} else {
			hasWritePrefix := strings.HasPrefix(desc, WriteDescriptionPrefix)
			if spec.Write && !hasWritePrefix {
				violations = append(violations, InvariantViolation{
					Tool:    name,
					Code:    "missing_write_prefix",
					Message: fmt.Sprintf("write tool description must start with %q", WriteDescriptionPrefix),
				})
			}
			if !spec.Write && hasWritePrefix {
				violations = append(violations, InvariantViolation{
					Tool:    name,
					Code:    "unexpected_write_prefix",
					Message: fmt.Sprintf("read-only tool description must not start with %q", WriteDescriptionPrefix),
				})
			}
		}

		if len(spec.CLIPath) == 0 {
			violations = append(violations, InvariantViolation{
				Tool:    name,
				Code:    "missing_cli_path",
				Message: "MCP tool must declare a CLIPath for CLI+MCP parity",
			})
		}
	}

	if len(violations) == 0 {
		return nil
	}

	parts := make([]string, len(violations))
	for i, v := range violations {
		parts[i] = v.Error()
	}
	return fmt.Errorf("%w: %s", ErrInvariantViolation, strings.Join(parts, "; "))
}
