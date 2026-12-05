// Package tools implements the functions the model can call (file access,
// search, shell, web) together with their safety checks and previews.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nusagent/nusagent/internal/llm"
)

// Env is the execution environment shared by all tools.
type Env struct {
	Cwd      string
	Stream   func(chunk string)       // live output sink (bash); may be nil
	Remember func(text string) error // persists a long-term memory note; may be nil
}

// Check is the result of a tool's pre-flight safety check.
type Check struct {
	NeedsApproval bool
	Blocked       string // non-empty: the call is refused outright, even with --yolo
	Title         string
	Preview       string
}

// Args are the decoded JSON arguments of a tool call.
type Args map[string]any

// String returns a string argument ("" if missing).
func (a Args) String(key string) string {
	if v, ok := a[key].(string); ok {
		return v
	}
	return ""
}

// Int returns an integer argument or def.
func (a Args) Int(key string, def int) int {
	switch v := a[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
			return n
		}
	}
	return def
}

// Bool returns a boolean argument.
func (a Args) Bool(key string) bool {
	switch v := a[key].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return false
}

// Tool is one callable function.
type Tool struct {
	Name        string
	Description string
	Parameters  map[string]any
	// Check decides whether the call needs user approval. nil means "never".
	Check func(a Args, env *Env) Check
	Run   func(ctx context.Context, a Args, env *Env) (string, error)
}

// Registry holds all tools.
type Registry struct {
	env   *Env
	tools map[string]*Tool
	order []string
}

// NewRegistry creates a registry with all built-in tools registered.
func NewRegistry(env *Env) *Registry {
	r := &Registry{env: env, tools: map[string]*Tool{}}
	registerFilesystem(r)
	registerBash(r)
	registerWeb(r)
	return r
}

// Env returns the environment (so the agent can attach streaming/memory hooks).
func (r *Registry) Env() *Env { return r.env }

// Register adds a tool.
func (r *Registry) Register(t *Tool) {
	if _, exists := r.tools[t.Name]; !exists {
		r.order = append(r.order, t.Name)
	}
	r.tools[t.Name] = t
}

// Specs returns the tool definitions to send to the model.
func (r *Registry) Specs() []llm.ToolSpec {
	specs := make([]llm.ToolSpec, 0, len(r.order))
	for _, name := range r.order {
		t := r.tools[name]
		specs = append(specs, llm.ToolSpec{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			},
		})
	}
	return specs
}

// Parse resolves a tool call into a tool and decoded arguments.
func (r *Registry) Parse(call llm.ToolCall) (*Tool, Args, error) {
	t, ok := r.tools[call.Function.Name]
	if !ok {
		return nil, nil, fmt.Errorf("unknown tool %q", call.Function.Name)
	}
	args := Args{}
	raw := strings.TrimSpace(call.Function.Arguments)
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return t, nil, fmt.Errorf("invalid JSON arguments: %v", err)
		}
	}
	return t, args, nil
}

// CheckCall runs the tool's safety check.
func (r *Registry) CheckCall(t *Tool, a Args) Check {
	if t.Check == nil {
		return Check{}
	}
	return t.Check(a, r.env)
}

// Run executes a tool.
func (r *Registry) Run(ctx context.Context, t *Tool, a Args) (string, error) {
	return t.Run(ctx, a, r.env)
}

// ---- helpers shared by tool implementations ----

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func prop(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

// abs resolves a user/model supplied path against the working directory.
func (e *Env) abs(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "." {
		return e.Cwd
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(e.Cwd, p)
	}
	return filepath.Clean(p)
}

// inside reports whether abs lies within the working directory.
func (e *Env) inside(abs string) bool {
	rel, err := filepath.Rel(e.Cwd, abs)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// display returns a short, readable path (relative when inside the project).
func (e *Env) display(abs string) string {
	if e.inside(abs) {
		if rel, err := filepath.Rel(e.Cwd, abs); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	return abs
}

func truncateMiddle(s string, max int) string {
	if len(s) <= max {
		return s
	}
	head := max * 2 / 3
	tail := max - head
	return s[:head] + fmt.Sprintf("\n\n… [%d characters truncated] …\n\n", len(s)-max) + s[len(s)-tail:]
}
