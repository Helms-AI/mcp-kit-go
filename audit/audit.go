// Package audit defines structured audit records and pluggable writers for
// MCP and CLI command invocations.
package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Status constants for audit entries.
const (
	StatusOK      = "ok"
	StatusError   = "error"
	StatusBlocked = "blocked"
)

// Entry is one structured audit record emitted for a command or tool call.
type Entry struct {
	Timestamp  time.Time         `json:"timestamp"`
	RequestID  string            `json:"request_id,omitempty"`
	Tool       string            `json:"tool,omitempty"`
	Operation  string            `json:"operation"`
	Caller     string            `json:"caller,omitempty"`
	ReadOnly   bool              `json:"read_only,omitempty"`
	Write      bool              `json:"write,omitempty"`
	Status     string            `json:"status"`
	DurationMS int64             `json:"duration_ms,omitempty"`
	Error      string            `json:"error,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

// Writer persists structured audit entries.
type Writer interface {
	Write(ctx context.Context, entry Entry) error
}

// NopWriter discards all audit entries.
type NopWriter struct{}

// Write implements Writer as a no-op.
func (NopWriter) Write(_ context.Context, _ Entry) error {
	return nil
}

// MemoryWriter is a concurrency-safe in-memory Writer intended for tests and
// short-lived processes.
type MemoryWriter struct {
	mu      sync.RWMutex
	entries []Entry
}

// NewMemoryWriter returns an empty MemoryWriter.
func NewMemoryWriter() *MemoryWriter {
	return &MemoryWriter{}
}

// Write appends entry to the in-memory log, stamping Timestamp when zero.
func (w *MemoryWriter) Write(ctx context.Context, entry Entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	}
	entry.Metadata = cloneMetadata(entry.Metadata)
	w.mu.Lock()
	w.entries = append(w.entries, entry)
	w.mu.Unlock()
	return nil
}

// Entries returns a shallow snapshot copy of all recorded entries.
func (w *MemoryWriter) Entries() []Entry {
	w.mu.RLock()
	defer w.mu.RUnlock()
	out := make([]Entry, len(w.entries))
	for i, e := range w.entries {
		e.Metadata = cloneMetadata(e.Metadata)
		out[i] = e
	}
	return out
}

// Reset clears all recorded entries.
func (w *MemoryWriter) Reset() {
	w.mu.Lock()
	w.entries = nil
	w.mu.Unlock()
}

// JSONLFileWriter appends one JSON-encoded Entry per line to a file.
type JSONLFileWriter struct {
	mu   sync.Mutex
	file *os.File
}

// NewJSONLFileWriter opens or creates path in append mode (creating parent
// directories as needed) with 0o600 permissions.
func NewJSONLFileWriter(path string) (*JSONLFileWriter, error) {
	if path == "" {
		return nil, errors.New("audit: file path is required")
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("audit: create directory %q: %w", dir, err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("audit: open %q: %w", path, err)
	}
	return &JSONLFileWriter{file: f}, nil
}

// Write encodes entry as a single JSON line and flushes it to the file.
func (w *JSONLFileWriter) Write(ctx context.Context, entry Entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("audit: marshal entry: %w", err)
	}
	line = append(line, '\n')

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return errors.New("audit: writer is closed")
	}
	if _, err := w.file.Write(line); err != nil {
		return fmt.Errorf("audit: write entry: %w", err)
	}
	return nil
}

// Close closes the underlying audit file.
func (w *JSONLFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

func cloneMetadata(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
