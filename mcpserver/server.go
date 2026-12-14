// Package mcpserver exposes a command.Registry over the official Go MCP SDK
// server, enforcing read-only tool stripping, ReadOnlyDescription swapping,
// request IDs, and structured audit logging.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Helms-AI/mcp-kit-go/audit"
	"github.com/Helms-AI/mcp-kit-go/command"
	"github.com/Helms-AI/mcp-kit-go/guards"
)

// Config configures an MCP Server built from a command.Registry.
type Config struct {
	Name            string
	Version         string
	Instructions    string
	ToolPrefix      string
	ReadOnly        bool
	Caller          string
	Audit           audit.Writer
	Invoker         command.Invoker
	SkipParityCheck bool
}

// Server wraps the official mcp.Server and a registered command.Registry.
type Server struct {
	cfg        Config
	reg        *command.Registry
	mcp        *mcp.Server
	registered []string
}

// New constructs a Server and registers every eligible MCP tool from reg.
// When cfg.ReadOnly is true, write tools are omitted and read tools swap their
// description to ReadOnlyDescription when provided.
func New(cfg Config, reg *command.Registry) (*Server, error) {
	if reg == nil {
		return nil, errors.New("mcpserver: registry is required")
	}
	if strings.TrimSpace(cfg.Name) == "" {
		return nil, errors.New("mcpserver: server Name is required")
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = "0.0.0"
	}
	if cfg.Caller == "" {
		cfg.Caller = "mcp:" + cfg.Name
	}
	if cfg.Audit == nil {
		cfg.Audit = audit.NopWriter{}
	}
	if cfg.Invoker == nil {
		cfg.Invoker = command.NewInvoker()
	}

	if !cfg.SkipParityCheck {
		if err := reg.VerifyParity(cfg.ToolPrefix); err != nil {
			return nil, fmt.Errorf("mcpserver: parity check failed: %w", err)
		}
	}

	impl := &mcp.Implementation{
		Name:    cfg.Name,
		Version: cfg.Version,
	}
	opts := &mcp.ServerOptions{
		Instructions: cfg.Instructions,
	}
	srv := &Server{
		cfg: cfg,
		reg: reg,
		mcp: mcp.NewServer(impl, opts),
	}

	wrap := srv.wrapToolCall
	for _, c := range reg.Commands() {
		if c.AddMCP(srv.mcp, cfg.ReadOnly, wrap, cfg.Invoker) {
			srv.registered = append(srv.registered, c.Meta().Tool)
		}
	}
	return srv, nil
}

// MCP returns the underlying official *mcp.Server.
func (s *Server) MCP() *mcp.Server {
	return s.mcp
}

// RegisteredTools returns the sorted list of MCP tool names exposed by this Server.
func (s *Server) RegisteredTools() []string {
	out := make([]string, len(s.registered))
	copy(out, s.registered)
	return out
}

// ServeStdio serves the MCP protocol over standard input/output until ctx is
// cancelled or the client disconnects.
func (s *Server) ServeStdio(ctx context.Context) error {
	return s.ServeTransport(ctx, &mcp.StdioTransport{})
}

// ServeTransport serves the MCP protocol over any official mcp.Transport
// (including mcp.NewInMemoryTransports() for tests).
func (s *Server) ServeTransport(ctx context.Context, transport mcp.Transport) error {
	if transport == nil {
		return errors.New("mcpserver: transport is required")
	}
	return s.mcp.Run(ctx, transport)
}

func (s *Server) wrapToolCall(
	ctx context.Context,
	_ command.Meta,
	call func(ctx context.Context, cmdCtx command.Context) (any, error),
) *mcp.CallToolResult {
	cmdCtx, ok := command.FromContext(ctx)
	if !ok {
		cmdCtx = command.Context{}
	}
	if strings.TrimSpace(cmdCtx.RequestID) == "" {
		cmdCtx.RequestID = guards.NewRequestID()
	}
	if s.cfg.ReadOnly {
		cmdCtx.ReadOnly = true
	}
	if cmdCtx.Audit == nil {
		cmdCtx.Audit = s.cfg.Audit
	}
	if cmdCtx.Caller == "" {
		cmdCtx.Caller = s.cfg.Caller
	}

	out, err := call(ctx, cmdCtx)
	if err != nil {
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
		}
	}

	encoded, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("marshal tool result: %v", err)}},
		}
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}},
	}
}
