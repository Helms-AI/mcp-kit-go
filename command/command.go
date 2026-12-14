// Package command defines the generic dual CLI + MCP command specification,
// invocation pipeline, and parity-checked registry for Helms AI MCP Kit.
package command

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Helms-AI/mcp-kit-go/audit"
	"github.com/Helms-AI/mcp-kit-go/guards"
)

var (
	// ErrReadOnlyBlocked is returned when a write operation is invoked under a
	// read-only command Context.
	ErrReadOnlyBlocked = errors.New("command: write operation blocked in read-only mode")
	// ErrNoCLI is returned by RunCLI when a Spec does not declare a CLI binding.
	ErrNoCLI = errors.New("command: no CLI binding defined")
	// ErrCommandNotFound is returned by DispatchCLI when argv does not match any
	// registered command path.
	ErrCommandNotFound = errors.New("command: not found")
)

type contextKey struct{}

// Context carries cross-cutting execution metadata shared across CLI and MCP
// invocations.
type Context struct {
	RequestID string
	ReadOnly  bool
	Audit     audit.Writer
	Caller    string
}

// WithContext attaches cmdCtx to ctx.
func WithContext(ctx context.Context, cmdCtx Context) context.Context {
	return context.WithValue(ctx, contextKey{}, cmdCtx)
}

// FromContext retrieves the Context attached to ctx, if present.
func FromContext(ctx context.Context) (Context, bool) {
	if ctx == nil {
		return Context{}, false
	}
	v, ok := ctx.Value(contextKey{}).(Context)
	return v, ok
}

// CLI binds command-line flags and positional arguments to a Spec's input In.
type CLI[In any] struct {
	Usage        string
	Flags        func(fs *flag.FlagSet, in *In)
	Args         func(in *In, positional []string) error
	Interspersed bool
}

// MCP describes the MCP tool projection of a Spec.
type MCP struct {
	Tool                string
	Description         string
	ReadOnlyDescription string
	Annotations         *mcp.ToolAnnotations
}

// Spec describes a single operation exposed via CLI, MCP, or both.
type Spec[In, Out any] struct {
	Name     string
	CLIPath  []string
	CLI      *CLI[In]
	MCP      *MCP
	Write    bool
	Validate func(In) error
	Run      func(ctx context.Context, cmdCtx Context, in In) (Out, error)
}

// Meta is the type-erased metadata of a Spec used by registries, parity
// verification, CLI help, and MCP server registration.
type Meta struct {
	Name                string
	CLIPath             []string
	Tool                string
	Description         string
	ReadOnlyDescription string
	Write               bool
	HasCLI              bool
	Usage               string
	Annotations         *mcp.ToolAnnotations
}

// MCPWrap bridges a typed Spec's MCP registration with the MCP server's
// execution envelope (context construction, JSON formatting, error mapping).
type MCPWrap func(ctx context.Context, meta Meta, call func(ctx context.Context, cmdCtx Context) (any, error)) *mcp.CallToolResult

// Command is a type-erased Spec stored in a Registry. Only Spec implements it.
type Command interface {
	Meta() Meta
	AddMCP(srv *mcp.Server, readOnly bool, wrap MCPWrap, inv Invoker) bool
	RunCLI(ctx context.Context, cmdCtx Context, inv Invoker, args []string) (any, error)
	spec()
}

// Invoker executes a typed operation with validation, read-only enforcement,
// and audit logging.
type Invoker interface {
	Invoke(ctx context.Context, cmdCtx Context, meta Meta, validate func() error, run func(context.Context, Context) (any, error)) (any, error)
}

// DefaultInvoker is the standard Invoker implementation:
//  1. Ensures cmdCtx.RequestID is populated.
//  2. Blocks Write operations when cmdCtx.ReadOnly is true (and audits the block).
//  3. Runs input validation before execution.
//  4. For Write operations, verifies the audit writer succeeds before returning
//     and records every invocation outcome (ok / error / blocked).
type DefaultInvoker struct{}

// NewInvoker returns a DefaultInvoker.
func NewInvoker() *DefaultInvoker {
	return &DefaultInvoker{}
}

// Invoke implements Invoker.
func (d *DefaultInvoker) Invoke(
	ctx context.Context,
	cmdCtx Context,
	meta Meta,
	validate func() error,
	run func(context.Context, Context) (any, error),
) (any, error) {
	if strings.TrimSpace(cmdCtx.RequestID) == "" {
		cmdCtx.RequestID = guards.NewRequestID()
	}
	writer := cmdCtx.Audit
	if writer == nil {
		writer = audit.NopWriter{}
	}

	start := time.Now()
	if meta.Write && cmdCtx.ReadOnly {
		_ = writer.Write(ctx, audit.Entry{
			Timestamp: start.UTC(),
			RequestID: cmdCtx.RequestID,
			Tool:      meta.Tool,
			Operation: meta.Name,
			Caller:    cmdCtx.Caller,
			ReadOnly:  true,
			Write:     true,
			Status:    audit.StatusBlocked,
			Error:     ErrReadOnlyBlocked.Error(),
		})
		return nil, fmt.Errorf("%w: %s", ErrReadOnlyBlocked, meta.Name)
	}

	if validate != nil {
		if err := validate(); err != nil {
			return nil, err
		}
	}

	if meta.Write {
		// Audit intent before executing a mutating operation; if the audit
		// sink rejects the write, refuse to mutate.
		if err := writer.Write(ctx, audit.Entry{
			Timestamp: start.UTC(),
			RequestID: cmdCtx.RequestID,
			Tool:      meta.Tool,
			Operation: meta.Name,
			Caller:    cmdCtx.Caller,
			ReadOnly:  cmdCtx.ReadOnly,
			Write:     true,
			Status:    "intent",
		}); err != nil {
			return nil, fmt.Errorf("command %q: audit pre-write failed: %w", meta.Name, err)
		}
	}

	callCtx := WithContext(ctx, cmdCtx)
	out, err := run(callCtx, cmdCtx)
	durMS := time.Since(start).Milliseconds()

	entry := audit.Entry{
		Timestamp:  time.Now().UTC(),
		RequestID:  cmdCtx.RequestID,
		Tool:       meta.Tool,
		Operation:  meta.Name,
		Caller:     cmdCtx.Caller,
		ReadOnly:   cmdCtx.ReadOnly,
		Write:      meta.Write,
		DurationMS: durMS,
		Status:     audit.StatusOK,
	}
	if err != nil {
		entry.Status = audit.StatusError
		entry.Error = err.Error()
	}
	_ = writer.Write(ctx, entry)
	return out, err
}

// Invoke runs a typed Spec[In, Out] through inv and returns the strongly typed Out.
func Invoke[In, Out any](ctx context.Context, inv Invoker, cmdCtx Context, s Spec[In, Out], in In) (Out, error) {
	var zero Out
	if inv == nil {
		inv = NewInvoker()
	}
	var validate func() error
	if s.Validate != nil {
		validate = func() error { return s.Validate(in) }
	}
	raw, err := inv.Invoke(ctx, cmdCtx, s.Meta(), validate, func(ctx context.Context, c Context) (any, error) {
		return s.Run(ctx, c, in)
	})
	if err != nil {
		return zero, err
	}
	out, ok := raw.(Out)
	if !ok {
		return zero, fmt.Errorf("command %q: unexpected result type %T", s.Name, raw)
	}
	return out, nil
}

// Meta returns s's type-erased metadata.
func (s Spec[In, Out]) Meta() Meta {
	m := Meta{
		Name:    s.Name,
		CLIPath: append([]string(nil), s.CLIPath...),
		Write:   s.Write,
		HasCLI:  s.CLI != nil,
	}
	if s.MCP != nil {
		m.Tool = s.MCP.Tool
		m.Description = s.MCP.Description
		m.ReadOnlyDescription = s.MCP.ReadOnlyDescription
		m.Annotations = s.MCP.Annotations
	}
	if s.CLI != nil {
		m.Usage = s.CLI.Usage
	}
	return m
}

func (Spec[In, Out]) spec() {}

// AddMCP registers s on srv when s.MCP is non-nil. In readOnly mode, write
// tools are skipped (returning false) and read-only tools swap Description to
// ReadOnlyDescription when provided.
func (s Spec[In, Out]) AddMCP(srv *mcp.Server, readOnly bool, wrap MCPWrap, inv Invoker) bool {
	if s.MCP == nil {
		return false
	}
	if readOnly && s.Write {
		return false
	}
	m := s.Meta()
	desc := s.MCP.Description
	if readOnly && strings.TrimSpace(s.MCP.ReadOnlyDescription) != "" {
		desc = s.MCP.ReadOnlyDescription
	}
	annotations := s.MCP.Annotations
	if annotations == nil {
		readOnlyHint := !s.Write
		annotations = &mcp.ToolAnnotations{ReadOnlyHint: readOnlyHint}
	}
	tool := &mcp.Tool{
		Name:        s.MCP.Tool,
		Description: desc,
		Annotations: annotations,
	}
	mcp.AddTool(srv, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		res := wrap(ctx, m, func(ctx context.Context, cmdCtx Context) (any, error) {
			return Invoke(ctx, inv, cmdCtx, s, in)
		})
		return res, nil, nil
	})
	return true
}

// RunCLI parses CLI flags and positional arguments into In and executes s
// through inv.
func (s Spec[In, Out]) RunCLI(ctx context.Context, cmdCtx Context, inv Invoker, args []string) (any, error) {
	if s.CLI == nil {
		return nil, fmt.Errorf("%s: %w", strings.Join(s.CLIPath, " "), ErrNoCLI)
	}
	fs := flag.NewFlagSet(strings.Join(s.CLIPath, " "), flag.ContinueOnError)
	var in In
	if s.CLI.Flags != nil {
		s.CLI.Flags(fs, &in)
	}
	pos, err := parseArgs(fs, args, s.CLI.Interspersed)
	if err != nil {
		return nil, err
	}
	switch {
	case s.CLI.Args != nil:
		if err := s.CLI.Args(&in, pos); err != nil {
			return nil, err
		}
	case len(pos) > 0:
		return nil, fmt.Errorf("%s takes no positional arguments", strings.Join(s.CLIPath, " "))
	}
	return Invoke(ctx, inv, cmdCtx, s, in)
}

func parseArgs(fs *flag.FlagSet, args []string, interspersed bool) ([]string, error) {
	if !interspersed {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		return fs.Args(), nil
	}
	var options, positional []string
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		if arg == "--" {
			positional = append(positional, args...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			positional = append(positional, arg)
			continue
		}
		options = append(options, arg)
		name, _, inline := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if f := fs.Lookup(name); f != nil && !inline && len(args) > 0 {
			if b, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !b.IsBoolFlag() {
				options = append(options, args[0])
				args = args[1:]
			}
		}
	}
	if err := fs.Parse(options); err != nil {
		return nil, err
	}
	return positional, nil
}
