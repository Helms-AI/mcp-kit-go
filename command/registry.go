package command

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/Helms-AI/mcp-kit-go/guards"
)

var (
	nameRe = regexp.MustCompile(`^[a-z][a-z0-9-]*(\.[a-z][a-z0-9-]*)*$`)
	wordRe = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// Registry holds all registered Commands indexed by operation name, MCP tool
// name, and CLI path.
type Registry struct {
	mu     sync.RWMutex
	byName map[string]Command
	byTool map[string]Command
	byCLI  map[string]Command
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry {
	return &Registry{
		byName: make(map[string]Command),
		byTool: make(map[string]Command),
		byCLI:  make(map[string]Command),
	}
}

// Register validates and adds a typed Spec[In, Out] to reg.
func Register[In, Out any](reg *Registry, spec Spec[In, Out]) error {
	if reg == nil {
		return fmt.Errorf("command %q: registry is nil", spec.Name)
	}
	if spec.Run == nil {
		return fmt.Errorf("command %q: Run is required", spec.Name)
	}
	return reg.Add(spec)
}

// Add validates and registers a type-erased Command.
func (r *Registry) Add(c Command) error {
	if c == nil {
		return fmt.Errorf("command: nil command")
	}
	m := c.Meta()
	if !nameRe.MatchString(m.Name) {
		return fmt.Errorf("command %q: invalid name", m.Name)
	}
	if m.Tool != "" || m.HasCLI {
		if err := validCLIPath(m.CLIPath); err != nil {
			return fmt.Errorf("command %q: %w", m.Name, err)
		}
	}
	if m.HasCLI && strings.TrimSpace(m.Usage) == "" {
		return fmt.Errorf("command %q: CLI binding requires Usage", m.Name)
	}

	cliKey := strings.Join(m.CLIPath, " ")

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, dup := r.byName[m.Name]; dup {
		return fmt.Errorf("command %q: already registered", m.Name)
	}
	if m.Tool != "" {
		if prev, dup := r.byTool[m.Tool]; dup {
			return fmt.Errorf("tool %q: already registered by %q", m.Tool, prev.Meta().Name)
		}
	}
	if m.HasCLI {
		if prev, dup := r.byCLI[cliKey]; dup {
			return fmt.Errorf("CLI path %q: already bound by %q", cliKey, prev.Meta().Name)
		}
		r.byCLI[cliKey] = c
	}
	r.byName[m.Name] = c
	if m.Tool != "" {
		r.byTool[m.Tool] = c
	}
	return nil
}

// Commands returns all registered commands sorted by operation Name.
func (r *Registry) Commands() []Command {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Command, 0, len(r.byName))
	for _, c := range r.byName {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Meta().Name < out[j].Meta().Name
	})
	return out
}

// ByName looks up a command by its operation name.
func (r *Registry) ByName(name string) (Command, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.byName[name]
	return c, ok
}

// ByTool looks up a command by its MCP tool name.
func (r *Registry) ByTool(tool string) (Command, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.byTool[tool]
	return c, ok
}

// ByCLIPath looks up a command by its exact CLI path words.
func (r *Registry) ByCLIPath(path ...string) (Command, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.byCLI[strings.Join(path, " ")]
	return c, ok
}

// DispatchCLI resolves the longest matching CLIPath prefix in argv and runs
// the matched Command with the remaining arguments.
func (r *Registry) DispatchCLI(ctx context.Context, cmdCtx Context, inv Invoker, argv []string) (any, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("%w: empty argv", ErrCommandNotFound)
	}

	r.mu.RLock()
	var matched Command
	matchedLen := 0
	for n := len(argv); n >= 1; n-- {
		key := strings.Join(argv[:n], " ")
		if c, ok := r.byCLI[key]; ok {
			matched = c
			matchedLen = n
			break
		}
	}
	r.mu.RUnlock()

	if matched == nil {
		return nil, fmt.Errorf("%w: %s", ErrCommandNotFound, strings.Join(argv, " "))
	}
	return matched.RunCLI(ctx, cmdCtx, inv, argv[matchedLen:])
}

// VerifyParity checks all registered MCP tools against Helms AI MCP Kit
// invariants (naming prefix, [WRITE] description prefix, and dual CLI+MCP
// parity). Every MCP tool must also have a runnable CLI binding.
func (r *Registry) VerifyParity(toolPrefix string) error {
	cmds := r.Commands()
	var descriptors []guards.ToolDescriptor
	for _, c := range cmds {
		m := c.Meta()
		if m.Tool == "" {
			continue
		}
		if !m.HasCLI {
			return fmt.Errorf("command %q (tool %q): missing CLI binding for CLI+MCP parity", m.Name, m.Tool)
		}
		descriptors = append(descriptors, guards.ToolDescriptor{
			Name:                m.Tool,
			Description:         m.Description,
			ReadOnlyDescription: m.ReadOnlyDescription,
			Write:               m.Write,
			CLIPath:             m.CLIPath,
		})
	}
	return guards.ValidateToolInvariants(toolPrefix, descriptors)
}

func validCLIPath(path []string) error {
	if len(path) == 0 {
		return fmt.Errorf("CLIPath is required")
	}
	for _, w := range path {
		if !wordRe.MatchString(w) {
			return fmt.Errorf("invalid CLI path segment %q", w)
		}
	}
	return nil
}
