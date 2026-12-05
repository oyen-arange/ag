// Package llm defines the provider-agnostic types used by the agent loop and
// the OpenAI-compatible implementation that talks to every supported backend.
package llm

import (
	"context"
)

// Message is a single chat message in OpenAI wire format.
type Message struct {
	Role       string     `json:"role"` // system | user | assistant | tool
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

// ToolCall is a function call requested by the model.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall holds the tool name and its JSON-encoded arguments.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolSpec describes a callable tool to the model.
type ToolSpec struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction is the JSON-schema description of a tool.
type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// Usage reports token consumption for one request.
type Usage struct {
	PromptTokens     int  `json:"prompt_tokens"`
	CompletionTokens int  `json:"completion_tokens"`
	TotalTokens      int  `json:"total_tokens"`
	Estimated        bool `json:"-"` // true when the provider returned no usage and we guessed
}

// ChatRequest is what the agent sends to a provider.
type ChatRequest struct {
	System   string
	Messages []Message
	Tools    []ToolSpec
}

// ChatResponse is the fully assembled result of a streamed completion.
type ChatResponse struct {
	Message      Message
	Usage        Usage
	FinishReason string
}

// Provider is implemented by every backend. All current backends speak the
// OpenAI chat-completions protocol, but the interface keeps the agent loop
// independent of that fact.
type Provider interface {
	// Name returns a short label (e.g. "openrouter") used in usage records.
	Name() string
	Model() string
	SetModel(model string)
	// Chat performs a streaming completion. onDelta (may be nil) receives text
	// chunks as they arrive.
	Chat(ctx context.Context, req ChatRequest, onDelta func(string)) (*ChatResponse, error)
}

// EstimateTokens is a cheap ~4 chars/token heuristic used when a backend does
// not report usage and for deciding when to compact the context.
func EstimateTokens(system string, msgs []Message) int {
	n := len(system)
	for _, m := range msgs {
		n += len(m.Content) + len(m.Role) + 8
		for _, tc := range m.ToolCalls {
			n += len(tc.Function.Name) + len(tc.Function.Arguments) + 8
		}
	}
	return n/4 + 1
}
