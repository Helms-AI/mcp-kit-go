package command

import (
	"context"
	"errors"
	"flag"
	"strings"
	"testing"

	"github.com/Helms-AI/mcp-kit-go/audit"
)

type echoIn struct {
	Text string `json:"text"`
	Loud bool   `json:"loud,omitempty"`
}

type echoOut struct {
	Echo string `json:"echo"`
}

type failingAuditWriter struct {
	err error
}

func (f failingAuditWriter) Write(_ context.Context, _ audit.Entry) error {
	return f.err
}

func TestRegistryRegisterDispatchAndParity(t *testing.T) {
	reg := NewRegistry()

	readSpec := Spec[echoIn, echoOut]{
		Name:    "demo.echo",
		CLIPath: []string{"echo"},
		CLI: &CLI[echoIn]{
			Usage:        "echo [--loud] TEXT",
			Interspersed: true,
			Flags: func(fs *flag.FlagSet, in *echoIn) {
				fs.BoolVar(&in.Loud, "loud", false, "uppercase output")
			},
			Args: func(in *echoIn, pos []string) error {
				if len(pos) != 1 {
					return errors.New("expected 1 positional arg")
				}
				in.Text = pos[0]
				return nil
			},
		},
		MCP: &MCP{
			Tool:                "demo_echo",
			Description:         "Echo text back.",
			ReadOnlyDescription: "Echo text back (read-only mode).",
		},
		Validate: func(in echoIn) error {
			if strings.TrimSpace(in.Text) == "" {
				return errors.New("text is required")
			}
			return nil
		},
		Run: func(ctx context.Context, cmdCtx Context, in echoIn) (echoOut, error) {
			if fromCtx, ok := FromContext(ctx); !ok || fromCtx.RequestID != cmdCtx.RequestID {
				return echoOut{}, errors.New("context missing cmdCtx")
			}
			out := in.Text
			if in.Loud {
				out = strings.ToUpper(out)
			}
			return echoOut{Echo: out}, nil
		},
	}

	writeSpec := Spec[echoIn, echoOut]{
		Name:    "demo.save",
		CLIPath: []string{"item", "save"},
		CLI: &CLI[echoIn]{
			Usage: "item save --text TEXT",
			Flags: func(fs *flag.FlagSet, in *echoIn) {
				fs.StringVar(&in.Text, "text", "", "text to save")
			},
		},
		MCP: &MCP{
			Tool:        "demo_save",
			Description: "[WRITE] Save text.",
		},
		Write: true,
		Run: func(_ context.Context, _ Context, in echoIn) (echoOut, error) {
			return echoOut{Echo: "saved:" + in.Text}, nil
		},
	}

	if err := Register(reg, readSpec); err != nil {
		t.Fatalf("Register readSpec failed: %v", err)
	}
	if err := Register(reg, writeSpec); err != nil {
		t.Fatalf("Register writeSpec failed: %v", err)
	}

	if err := reg.VerifyParity("demo"); err != nil {
		t.Fatalf("VerifyParity failed: %v", err)
	}

	if _, ok := reg.ByName("demo.echo"); !ok {
		t.Fatal("ByName failed")
	}
	if _, ok := reg.ByTool("demo_save"); !ok {
		t.Fatal("ByTool failed")
	}
	if _, ok := reg.ByCLIPath("item", "save"); !ok {
		t.Fatal("ByCLIPath failed")
	}
	if len(reg.Commands()) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(reg.Commands()))
	}

	// Dispatch CLI with interspersed flag after positional arg.
	memAudit := audit.NewMemoryWriter()
	cmdCtx := Context{
		RequestID: "req-cli-1",
		Caller:    "cli",
		Audit:     memAudit,
	}
	raw, err := reg.DispatchCLI(context.Background(), cmdCtx, NewInvoker(), []string{"echo", "hello", "--loud"})
	if err != nil {
		t.Fatalf("DispatchCLI echo failed: %v", err)
	}
	if res, ok := raw.(echoOut); !ok || res.Echo != "HELLO" {
		t.Fatalf("unexpected echo result: %#v", raw)
	}

	// Dispatch multi-word CLI path for write.
	raw, err = reg.DispatchCLI(context.Background(), cmdCtx, NewInvoker(), []string{"item", "save", "--text", "note"})
	if err != nil {
		t.Fatalf("DispatchCLI save failed: %v", err)
	}
	if res, ok := raw.(echoOut); !ok || res.Echo != "saved:note" {
		t.Fatalf("unexpected save result: %#v", raw)
	}

	// Read-only context blocks write operation and audits the block.
	roCtx := Context{
		RequestID: "req-ro-1",
		ReadOnly:  true,
		Caller:    "cli",
		Audit:     memAudit,
	}
	if _, err := reg.DispatchCLI(context.Background(), roCtx, NewInvoker(), []string{"item", "save", "--text", "nope"}); !errors.Is(err, ErrReadOnlyBlocked) {
		t.Fatalf("expected ErrReadOnlyBlocked, got %v", err)
	}

	// Audit entries: 1 read ok + 2 for write (intent + ok) + 1 blocked = 4
	if got := len(memAudit.Entries()); got != 4 {
		t.Fatalf("expected 4 audit entries, got %d: %+v", got, memAudit.Entries())
	}

	// Failing audit writer must abort a write before Run executes.
	ran := false
	guardedWrite := Spec[echoIn, echoOut]{
		Name: "demo.guarded",
		Write: true,
		Run: func(_ context.Context, _ Context, _ echoIn) (echoOut, error) {
			ran = true
			return echoOut{}, nil
		},
	}
	_, err = Invoke(context.Background(), NewInvoker(), Context{
		Audit: failingAuditWriter{err: errors.New("disk full")},
	}, guardedWrite, echoIn{Text: "x"})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("expected audit pre-write failure, got %v", err)
	}
	if ran {
		t.Fatal("write Run must not execute when audit pre-write fails")
	}

	// Unknown CLI command
	if _, err := reg.DispatchCLI(context.Background(), cmdCtx, NewInvoker(), []string{"unknown"}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("expected ErrCommandNotFound, got %v", err)
	}
	if _, err := reg.DispatchCLI(context.Background(), cmdCtx, NewInvoker(), nil); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("expected ErrCommandNotFound on empty argv, got %v", err)
	}
}

func TestRegistryValidationErrors(t *testing.T) {
	if err := Register[echoIn, echoOut](nil, Spec[echoIn, echoOut]{Name: "a"}); err == nil {
		t.Fatal("expected error for nil registry")
	}
	reg := NewRegistry()
	if err := Register(reg, Spec[echoIn, echoOut]{Name: "a"}); err == nil {
		t.Fatal("expected error for missing Run")
	}
	if err := reg.Add(nil); err == nil {
		t.Fatal("expected error for nil command")
	}
	if err := Register(reg, Spec[echoIn, echoOut]{
		Name: "INVALID_NAME",
		Run:  func(_ context.Context, _ Context, _ echoIn) (echoOut, error) { return echoOut{}, nil },
	}); err == nil {
		t.Fatal("expected error for invalid command name")
	}
	if err := Register(reg, Spec[echoIn, echoOut]{
		Name: "demo.nocli",
		MCP:  &MCP{Tool: "demo_nocli", Description: "No CLI path."},
		Run:  func(_ context.Context, _ Context, _ echoIn) (echoOut, error) { return echoOut{}, nil },
	}); err == nil {
		t.Fatal("expected error for MCP tool missing CLIPath")
	}
	if err := Register(reg, Spec[echoIn, echoOut]{
		Name:    "demo.nousage",
		CLIPath: []string{"nousage"},
		CLI:     &CLI[echoIn]{},
		Run:     func(_ context.Context, _ Context, _ echoIn) (echoOut, error) { return echoOut{}, nil },
	}); err == nil {
		t.Fatal("expected error for CLI missing Usage")
	}

	// MCP tool with CLIPath but no CLI binding fails VerifyParity.
	if err := Register(reg, Spec[echoIn, echoOut]{
		Name:    "demo.half",
		CLIPath: []string{"half"},
		MCP:     &MCP{Tool: "demo_half", Description: "Half bound."},
		Run:     func(_ context.Context, _ Context, _ echoIn) (echoOut, error) { return echoOut{}, nil },
	}); err != nil {
		t.Fatalf("unexpected Register error: %v", err)
	}
	if err := reg.VerifyParity("demo"); err == nil {
		t.Fatal("expected VerifyParity to fail when CLI binding is missing")
	}
	cmd, _ := reg.ByName("demo.half")
	if _, err := cmd.RunCLI(context.Background(), Context{}, NewInvoker(), nil); !errors.Is(err, ErrNoCLI) {
		t.Fatalf("expected ErrNoCLI, got %v", err)
	}
}

func TestCommandAddMCPAndEdgeCases(t *testing.T) {
	if _, ok := FromContext(nil); ok {
		t.Fatal("FromContext(nil) should return false")
	}

	// Spec with no MCP returns false from AddMCP.
	cliOnly := Spec[echoIn, echoOut]{
		Name:    "demo.cli",
		CLIPath: []string{"cli"},
		CLI: &CLI[echoIn]{
			Usage:        "cli [--text TEXT]",
			Interspersed: true,
			Flags: func(fs *flag.FlagSet, in *echoIn) {
				fs.StringVar(&in.Text, "text", "", "text")
			},
		},
		Validate: func(in echoIn) error {
			if in.Text == "invalid" {
				return errors.New("validation failed")
			}
			return nil
		},
		Run: func(_ context.Context, _ Context, in echoIn) (echoOut, error) {
			if in.Text == "fail" {
				return echoOut{}, errors.New("run failed")
			}
			return echoOut{Echo: in.Text}, nil
		},
	}
	if cliOnly.AddMCP(nil, false, nil, nil) {
		t.Fatal("expected AddMCP to return false when MCP is nil")
	}

	// Write spec skipped in read-only mode.
	writeSpec := Spec[echoIn, echoOut]{
		Name: "demo.w",
		MCP:  &MCP{Tool: "demo_w", Description: "[WRITE] write"},
		Write: true,
		Run:  func(_ context.Context, _ Context, in echoIn) (echoOut, error) { return echoOut{Echo: in.Text}, nil },
	}
	if writeSpec.AddMCP(nil, true, nil, nil) {
		t.Fatal("expected AddMCP to skip write spec in read-only mode")
	}

	// Interspersed flag with value + "--" separator -> extra positional rejected
	if _, err := cliOnly.RunCLI(context.Background(), Context{}, nil, []string{"--text", "ok", "--", "extra"}); err == nil {
		t.Fatal("expected error for unexpected positional argument")
	}
	// Unknown flag error
	if _, err := cliOnly.RunCLI(context.Background(), Context{}, nil, []string{"--unknown"}); err == nil {
		t.Fatal("expected error for unknown flag")
	}
	// Validate error
	if _, err := cliOnly.RunCLI(context.Background(), Context{}, nil, []string{"--text", "invalid"}); err == nil {
		t.Fatal("expected validation error")
	}
	// Run error audited with StatusError
	mem := audit.NewMemoryWriter()
	if _, err := cliOnly.RunCLI(context.Background(), Context{Audit: mem}, NewInvoker(), []string{"--text", "fail"}); err == nil {
		t.Fatal("expected run error")
	}
	if entries := mem.Entries(); len(entries) != 1 || entries[0].Status != audit.StatusError {
		t.Fatalf("expected 1 error audit entry, got %+v", entries)
	}

	// Duplicate name, tool, and CLI path checks
	reg := NewRegistry()
	base := Spec[echoIn, echoOut]{
		Name:    "demo.one",
		CLIPath: []string{"one"},
		CLI:     &CLI[echoIn]{Usage: "one"},
		MCP:     &MCP{Tool: "demo_one", Description: "One."},
		Run:     func(_ context.Context, _ Context, _ echoIn) (echoOut, error) { return echoOut{}, nil },
	}
	if err := Register(reg, base); err != nil {
		t.Fatalf("Register base: %v", err)
	}
	if err := Register(reg, base); err == nil {
		t.Fatal("expected duplicate name error")
	}
	dupTool := base
	dupTool.Name = "demo.two"
	dupTool.CLIPath = []string{"two"}
	if err := Register(reg, dupTool); err == nil {
		t.Fatal("expected duplicate tool error")
	}
	dupCLI := base
	dupCLI.Name = "demo.three"
	dupCLI.MCP = &MCP{Tool: "demo_three", Description: "Three."}
	if err := Register(reg, dupCLI); err == nil {
		t.Fatal("expected duplicate CLI path error")
	}
	badSeg := base
	badSeg.Name = "demo.badseg"
	badSeg.CLIPath = []string{"BAD_SEG"}
	if err := Register(reg, badSeg); err == nil {
		t.Fatal("expected invalid CLI path segment error")
	}
}
