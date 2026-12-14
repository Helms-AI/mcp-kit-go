package mcpserver

import (
	"context"
	"errors"
	"flag"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Helms-AI/mcp-kit-go/audit"
	"github.com/Helms-AI/mcp-kit-go/command"
)

type getIn struct {
	ID string `json:"id" jsonschema:"item identifier"`
}

type getOut struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

func buildTestRegistry(t *testing.T) *command.Registry {
	t.Helper()
	reg := command.NewRegistry()

	err := command.Register(reg, command.Spec[getIn, getOut]{
		Name:    "demo.get",
		CLIPath: []string{"get"},
		CLI: &command.CLI[getIn]{
			Usage: "get --id ID",
			Flags: func(fs *flag.FlagSet, in *getIn) {
				fs.StringVar(&in.ID, "id", "", "item id")
			},
		},
		MCP: &command.MCP{
			Tool:                "demo_get",
			Description:         "Read an item. Supports follow-up updates.",
			ReadOnlyDescription: "Read an item (read-only mode; mutations disabled).",
		},
		Run: func(_ context.Context, _ command.Context, in getIn) (getOut, error) {
			if in.ID == "boom" {
				return getOut{}, errors.New("item not found")
			}
			return getOut{ID: in.ID, Value: "val-" + in.ID}, nil
		},
	})
	if err != nil {
		t.Fatalf("register demo.get: %v", err)
	}

	err = command.Register(reg, command.Spec[getIn, getOut]{
		Name:    "demo.delete",
		CLIPath: []string{"delete"},
		CLI: &command.CLI[getIn]{
			Usage: "delete --id ID",
			Flags: func(fs *flag.FlagSet, in *getIn) {
				fs.StringVar(&in.ID, "id", "", "item id")
			},
		},
		MCP: &command.MCP{
			Tool:        "demo_delete",
			Description: "[WRITE] Delete an item.",
		},
		Write: true,
		Run: func(_ context.Context, _ command.Context, in getIn) (getOut, error) {
			return getOut{ID: in.ID, Value: "deleted"}, nil
		},
	})
	if err != nil {
		t.Fatalf("register demo.delete: %v", err)
	}

	return reg
}

func TestServerValidation(t *testing.T) {
	if _, err := New(Config{Name: "demo"}, nil); err == nil {
		t.Fatal("expected error for nil registry")
	}
	if _, err := New(Config{}, command.NewRegistry()); err == nil {
		t.Fatal("expected error for empty Name")
	}

	badReg := command.NewRegistry()
	_ = command.Register(badReg, command.Spec[getIn, getOut]{
		Name:    "demo.bad",
		CLIPath: []string{"bad"},
		CLI:     &command.CLI[getIn]{Usage: "bad"},
		MCP:     &command.MCP{Tool: "demo_bad", Description: "Missing write prefix"},
		Write:   true,
		Run:     func(_ context.Context, _ command.Context, _ getIn) (getOut, error) { return getOut{}, nil },
	})
	if _, err := New(Config{Name: "demo", ToolPrefix: "demo"}, badReg); err == nil {
		t.Fatal("expected parity check failure")
	}
}

func TestServerFullAndReadOnlyOverInMemoryTransport(t *testing.T) {
	reg := buildTestRegistry(t)
	memAudit := audit.NewMemoryWriter()

	// 1. Full read/write mode exposes both tools and executes both.
	srv, err := New(Config{
		Name:       "demo",
		Version:    "0.1.0",
		ToolPrefix: "demo",
		Audit:      memAudit,
	}, reg)
	if err != nil {
		t.Fatalf("New full server failed: %v", err)
	}
	if srv.MCP() == nil {
		t.Fatal("MCP() returned nil")
	}
	if got := srv.RegisteredTools(); len(got) != 2 {
		t.Fatalf("expected 2 registered tools, got %v", got)
	}
	if err := srv.ServeTransport(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil transport")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tServer, tClient := mcp.NewInMemoryTransports()
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- srv.ServeTransport(ctx, tServer)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, tClient, nil)
	if err != nil {
		t.Fatalf("client Connect failed: %v", err)
	}

	listed, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if len(listed.Tools) != 2 {
		t.Fatalf("expected 2 tools in full mode, got %d", len(listed.Tools))
	}

	// Call read tool
	callRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "demo_get",
		Arguments: map[string]any{"id": "42"},
	})
	if err != nil {
		t.Fatalf("CallTool demo_get failed: %v", err)
	}
	if callRes.IsError {
		t.Fatalf("expected non-error tool result, got %+v", callRes)
	}
	text := callRes.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, "val-42") {
		t.Fatalf("unexpected tool output: %s", text)
	}

	// Call read tool with error
	errRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "demo_get",
		Arguments: map[string]any{"id": "boom"},
	})
	if err != nil {
		t.Fatalf("CallTool boom transport error: %v", err)
	}
	if !errRes.IsError || !strings.Contains(errRes.Content[0].(*mcp.TextContent).Text, "item not found") {
		t.Fatalf("expected IsError with item not found, got %+v", errRes)
	}

	_ = session.Close()
	cancel()
	<-serverDone

	if len(memAudit.Entries()) != 2 {
		t.Fatalf("expected 2 audit entries from MCP calls, got %d", len(memAudit.Entries()))
	}

	// 2. Read-only mode strips write tools and swaps ReadOnlyDescription.
	roSrv, err := New(Config{
		Name:       "demo",
		Version:    "0.1.0",
		ToolPrefix: "demo",
		ReadOnly:   true,
	}, reg)
	if err != nil {
		t.Fatalf("New read-only server failed: %v", err)
	}
	if got := roSrv.RegisteredTools(); len(got) != 1 || got[0] != "demo_get" {
		t.Fatalf("expected only [demo_get] in read-only mode, got %v", got)
	}

	roCtx, roCancel := context.WithCancel(context.Background())
	defer roCancel()

	roTServer, roTClient := mcp.NewInMemoryTransports()
	roDone := make(chan error, 1)
	go func() {
		roDone <- roSrv.ServeTransport(roCtx, roTServer)
	}()

	roSession, err := client.Connect(roCtx, roTClient, nil)
	if err != nil {
		t.Fatalf("ro client Connect failed: %v", err)
	}
	roList, err := roSession.ListTools(roCtx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ro ListTools failed: %v", err)
	}
	if len(roList.Tools) != 1 {
		t.Fatalf("expected 1 tool in read-only mode, got %d", len(roList.Tools))
	}
	if roList.Tools[0].Name != "demo_get" {
		t.Fatalf("expected demo_get, got %s", roList.Tools[0].Name)
	}
	if roList.Tools[0].Description != "Read an item (read-only mode; mutations disabled)." {
		t.Fatalf("expected ReadOnlyDescription swap, got %q", roList.Tools[0].Description)
	}

	_ = roSession.Close()
	roCancel()
	<-roDone
}
