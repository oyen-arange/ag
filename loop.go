// Package agent implements the ReAct-style loop: call the model, execute the
// requested tools (with approval gates), feed results back, repeat.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/nusagent/nusagent/internal/config"
	"github.com/nusagent/nusagent/internal/llm"
	"github.com/nusagent/nusagent/internal/storage"
	"github.com/nusagent/nusagent/internal/tools"
)

// EventKind identifies what an Event carries.
type EventKind int

const (
	EvText       EventKind = iota // streamed assistant text delta
	EvToolStart                   // a tool call is about to run (Tool, Text=summary)
	EvToolOutput                  // live output chunk from a running tool
	EvToolResult                  // final tool output (Tool, Text)
	EvInfo                        // informational message
	EvError                       // non-fatal error message
	EvUsage                       // usage totals changed
	EvDone                        // the assistant finished its turn
)

// Event is emitted to the UI while the agent works.
type Event struct {
	Kind EventKind
	Text string
	Tool string
}

// Decision is the user's answer to an approval request.
type Decision int

const (
	Deny Decision = iota
	AllowOnce
	AllowAlways
)

// ApprovalRequest describes an action awaiting confirmation.
type ApprovalRequest struct {
	Tool    string
	Title   string
	Preview string
}

// Totals are the token/cost totals of the current session.
type Totals struct {
	Prompt     int
	Completion int
	Total      int
	Cost       float64
}

const maxSteps = 60

// Agent holds the conversation state and runs the loop.
type Agent struct {
	Provider      llm.Provider
	Label         string // provider kind used in usage records ("openrouter", "custom", ...)
	Tools         *tools.Registry
	Store         *storage.Store
	Cwd           string
	SessionID     int64
	Messages      []llm.Message
	System        string
	Yolo          bool
	ContextWindow int
	Pricing       map[string]config.Price

	OnEvent func(Event)
	Approve func(ctx context.Context, req ApprovalRequest) Decision

	mu        sync.Mutex
	stats     Totals
	allowed   map[string]bool
	ctxTokens int // best estimate of the size of the next prompt (0 = unknown)

	compactFailed bool // stop retrying auto-compaction within one Run after a failure
}

// New creates an agent. Call UseProfile and NewSession (or LoadSession) before Run.
func New(reg *tools.Registry, st *storage.Store, cwd string) *Agent {
	a := &Agent{
		Tools:         reg,
		Store:         st,
		Cwd:           cwd,
		ContextWindow: 32000,
		allowed:       map[string]bool{},
	}
	env := reg.Env()
	env.Stream = func(s string) { a.emit(Event{Kind: EvToolOutput, Text: s}) }
	env.Remember = func(t string) error {
		if st == nil {
			return errors.New("no database")
		}
		return st.AddMemory(t)
	}
	a.RefreshSystem()
	return a
}

// UseProfile switches the LLM backend.
func (a *Agent) UseProfile(p config.Profile) {
	a.Provider = p.NewClient()
	a.Label = p.Kind
	a.ContextWindow = config.ContextWindowFor(p.Model, p.ContextWindow)
}

// SetModel changes the model of the current provider.
func (a *Agent) SetModel(model string, ctxOverride int) {
	a.Provider.SetModel(model)
	a.ContextWindow = config.ContextWindowFor(model, ctxOverride)
}

// RefreshSystem rebuilds the system prompt (project file, skills, memory).
func (a *Agent) RefreshSystem() {
	var mem []string
	if a.Store != nil {
		mem, _ = a.Store.Memories(30)
	}
	a.System = BuildSystemPrompt(a.Cwd, mem)
}

// NewSession starts a fresh, empty session.
func (a *Agent) NewSession() error {
	a.Messages = nil
	a.ctxTokens = 0
	a.mu.Lock()
	a.stats = Totals{}
	a.mu.Unlock()
	a.allowed = map[string]bool{}
	a.RefreshSystem()
	if a.Store == nil {
		return nil
	}
	id, err := a.Store.CreateSession("", a.Cwd)
	if err != nil {
		return err
	}
	a.SessionID = id
	return nil
}

// LoadSession resumes a stored session.
func (a *Agent) LoadSession(id int64) error {
	if a.Store == nil {
		return errors.New("no database")
	}
	msgs, err := a.Store.LoadMessages(id)
	if err != nil {
		return err
	}
	a.Messages = msgs
	a.SessionID = id
	a.ctxTokens = 0
	a.mu.Lock()
	a.stats = Totals{}
	a.mu.Unlock()
	a.RefreshSystem()
	return nil
}

// Snapshot returns the session's token/cost totals.
func (a *Agent) Snapshot() Totals {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stats
}

func (a *Agent) emit(e Event) {
	if a.OnEvent != nil {
		a.OnEvent(e)
	}
}

func (a *Agent) append(m llm.Message) {
	a.Messages = append(a.Messages, m)
	if a.ctxTokens > 0 {
		a.ctxTokens += llm.EstimateTokens("", []llm.Message{m})
	}
	if a.Store != nil {
		_ = a.Store.AppendMessage(a.SessionID, m)
	}
}

func (a *Agent) contextSize() int {
	if a.ctxTokens > 0 {
		return a.ctxTokens
	}
	return llm.EstimateTokens(a.System, a.Messages)
}

func (a *Agent) recordUsage(u llm.Usage) {
	model := a.Provider.Model()
	cost := config.EstimateCost(model, u.PromptTokens, u.CompletionTokens, a.Pricing)
	a.mu.Lock()
	a.stats.Prompt += u.PromptTokens
	a.stats.Completion += u.CompletionTokens
	a.stats.Total += u.TotalTokens
	a.stats.Cost += cost
	a.mu.Unlock()
	a.ctxTokens = u.PromptTokens
	if a.Store != nil {
		_ = a.Store.RecordUsage(storage.UsageRecord{
			SessionID: a.SessionID, Provider: a.Label, Model: model,
			Prompt: u.PromptTokens, Completion: u.CompletionTokens, Total: u.TotalTokens, Cost: cost,
		})
	}
	a.emit(Event{Kind: EvUsage})
}

// Run appends the user's input and loops until the model stops calling tools.
func (a *Agent) Run(ctx context.Context, input string) error {
	if a.Provider == nil {
		return errors.New("no provider configured; run `nusagent setup`")
	}
	a.append(llm.Message{Role: "user", Content: input})
	a.compactFailed = false

	overflowRetries := 0
	for step := 0; step < maxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		a.maybeCompact(ctx)

		resp, err := a.Provider.Chat(ctx, llm.ChatRequest{
			System:   a.System,
			Messages: a.Messages,
			Tools:    a.Tools.Specs(),
		}, func(d string) { a.emit(Event{Kind: EvText, Text: d}) })
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if isContextOverflow(err) && overflowRetries < 2 {
				overflowRetries++
				a.emit(Event{Kind: EvInfo, Text: "Context window exceeded — compacting and retrying…"})
				if cerr := a.Compact(ctx, false); cerr == nil {
					continue
				}
			}
			return err
		}

		a.recordUsage(resp.Usage)
		a.append(resp.Message)

		if len(resp.Message.ToolCalls) == 0 {
			a.emit(Event{Kind: EvDone})
			return nil
		}
		a.execTools(ctx, resp.Message.ToolCalls)
	}
	a.emit(Event{Kind: EvInfo, Text: fmt.Sprintf("Stopped after %d steps. Send a message to continue.", maxSteps)})
	a.emit(Event{Kind: EvDone})
	return nil
}

func isContextOverflow(err error) bool {
	s := strings.ToLower(err.Error())
	for _, needle := range []string{"context length", "context_length", "maximum context", "too many tokens", "prompt is too long", "context window"} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

func (a *Agent) execTools(ctx context.Context, calls []llm.ToolCall) {
	for i, call := range calls {
		if ctx.Err() != nil {
			// Every tool_call needs a matching tool message, or the next request is invalid.
			for _, rest := range calls[i:] {
				a.append(llm.Message{Role: "tool", ToolCallID: rest.ID, Name: rest.Function.Name, Content: "Cancelled by the user."})
			}
			return
		}
		a.execOne(ctx, call)
	}
}

func (a *Agent) execOne(ctx context.Context, call llm.ToolCall) {
	name := call.Function.Name
	finish := func(out string) {
		if strings.TrimSpace(out) == "" {
			out = "(no output)"
		}
		a.emit(Event{Kind: EvToolResult, Tool: name, Text: out})
		a.append(llm.Message{Role: "tool", ToolCallID: call.ID, Name: name, Content: out})
	}

	tool, args, err := a.Tools.Parse(call)
	if err != nil {
		a.emit(Event{Kind: EvToolStart, Tool: name, Text: oneLine(call.Function.Arguments, 100)})
		finish("Error: " + err.Error())
		return
	}
	a.emit(Event{Kind: EvToolStart, Tool: name, Text: summarizeArgs(name, args)})

	chk := a.Tools.CheckCall(tool, args)
	if chk.Blocked != "" {
		finish("Blocked: " + chk.Blocked)
		return
	}
	if chk.NeedsApproval && !a.Yolo && !a.allowed[name] {
		dec := Deny
		if a.Approve != nil {
			dec = a.Approve(ctx, ApprovalRequest{Tool: name, Title: chk.Title, Preview: chk.Preview})
		}
		switch dec {
		case Deny:
			finish("The user denied this action. Do not retry it; propose an alternative or ask the user what they prefer.")
			return
		case AllowAlways:
			a.allowed[name] = true
		}
	}

	out, err := a.Tools.Run(ctx, tool, args)
	if err != nil {
		out = "Error: " + err.Error()
	}
	finish(out)
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

func summarizeArgs(name string, a tools.Args) string {
	switch name {
	case "bash":
		return oneLine(a.String("command"), 120)
	case "read_file", "view_file", "write_file", "edit_file":
		return a.String("path")
	case "glob":
		return a.String("pattern")
	case "grep":
		s := a.String("pattern")
		if p := a.String("path"); p != "" {
			s += "  in " + p
		}
		return oneLine(s, 120)
	case "ls":
		if p := a.String("path"); p != "" {
			return p
		}
		return "."
	case "fetch_url":
		return a.String("url")
	}
	b, _ := json.Marshal(a)
	return oneLine(string(b), 120)
}
