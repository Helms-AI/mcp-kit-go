package audit

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNopWriter(t *testing.T) {
	var w NopWriter
	if err := w.Write(context.Background(), Entry{Operation: "ping", Status: StatusOK}); err != nil {
		t.Fatalf("NopWriter.Write error: %v", err)
	}
}

func TestMemoryWriter(t *testing.T) {
	w := NewMemoryWriter()
	meta := map[string]string{"k": "v"}
	if err := w.Write(context.Background(), Entry{
		RequestID: "req-1",
		Operation: "tickets.list",
		Status:    StatusOK,
		Metadata:  meta,
	}); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	// Mutating original map must not affect stored entry.
	meta["k"] = "mutated"

	entries := w.Entries()
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	if entries[0].Timestamp.IsZero() {
		t.Fatal("expected Timestamp to be populated")
	}
	if entries[0].Metadata["k"] != "v" {
		t.Fatalf("expected cloned metadata v, got %q", entries[0].Metadata["k"])
	}

	// Cancelled context must fail.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := w.Write(ctx, Entry{Operation: "x", Status: StatusOK}); err == nil {
		t.Fatal("expected error on cancelled context")
	}

	w.Reset()
	if len(w.Entries()) != 0 {
		t.Fatalf("expected 0 entries after Reset, got %d", len(w.Entries()))
	}
}

func TestJSONLFileWriter(t *testing.T) {
	if _, err := NewJSONLFileWriter(""); err == nil {
		t.Fatal("expected error for empty path")
	}

	path := filepath.Join(t.TempDir(), "nested", "audit.jsonl")
	w, err := NewJSONLFileWriter(path)
	if err != nil {
		t.Fatalf("NewJSONLFileWriter failed: %v", err)
	}

	if err := w.Write(context.Background(), Entry{
		RequestID: "req-1",
		Tool:      "demo_write",
		Operation: "demo.write",
		Caller:    "cli",
		Write:     true,
		Status:    StatusOK,
	}); err != nil {
		t.Fatalf("Write 1 failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := w.Write(ctx, Entry{Operation: "x", Status: StatusOK}); err == nil {
		t.Fatal("expected error on cancelled context")
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	// Double close is safe.
	if err := w.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	// Write after close must fail.
	if err := w.Write(context.Background(), Entry{Operation: "x", Status: StatusOK}); err == nil {
		t.Fatal("expected error writing to closed JSONLFileWriter")
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 JSONL line, got %d", len(lines))
	}
	var decoded Entry
	if err := json.Unmarshal([]byte(lines[0]), &decoded); err != nil {
		t.Fatalf("unmarshal line: %v", err)
	}
	if decoded.RequestID != "req-1" || decoded.Tool != "demo_write" || !decoded.Write {
		t.Fatalf("unexpected decoded entry: %+v", decoded)
	}
}
