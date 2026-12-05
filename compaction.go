package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nusagent/nusagent/internal/llm"
)

// compactThreshold is the fraction of the context window at which the
// conversation is summarized automatically.
const compactThreshold = 0.85

const summarizerPrompt = `You compress coding-agent conversations. Write a dense, factual summary that lets the agent continue seamlessly. Include:
1. The user's overall goal and any explicit requirements or preferences.
2. What has been done so far: files created/modified/read (with paths), commands run and their important results, decisions made and why.
3. The current state: what works, what is failing (exact error messages if relevant), and the immediate next steps / TODOs.
4. Key facts discovered about the codebase (structure, conventions, commands) that would be expensive to rediscover.
Do not call tools. Do not address the user. Use compact bullet points. Keep it under 900 words.`

// maybeCompact summarizes the history when it nears the context limit.
func (a *Agent) maybeCompact(ctx context.Context) {
	if a.compactFailed || a.ContextWindow <= 0 || len(a.Messages) < 6 {
		return
	}
	if float64(a.contextSize()) < compactThreshold*float64(a.ContextWindow) {
		return
	}
	a.emit(Event{Kind: EvInfo, Text: fmt.Sprintf("Context is ~%d%% full — compacting the conversation…",
		a.contextSize()*100/a.ContextWindow)})
	if err := a.Compact(ctx, false); err != nil && ctx.Err() == nil {
		a.compactFailed = true
		a.emit(Event{Kind: EvError, Text: "Compaction failed: " + err.Error()})
	}
}

// Compact replaces the history with an LLM-written summary and continues in a
// new stored session. With all=false the latest user turn is kept verbatim
// (used automatically, mid-task); with all=true everything is summarized
// (the /compact command).
func (a *Agent) Compact(ctx context.Context, all bool) error {
	if a.Provider == nil {
		return errors.New("no provider configured")
	}
	if len(a.Messages) < 2 {
		return errors.New("nothing to compact yet")
	}

	head := a.Messages
	var tail []llm.Message
	if !all {
		if idx := lastUserIndex(a.Messages); idx > 0 {
			head = a.Messages[:idx]
			tail = append([]llm.Message(nil), a.Messages[idx:]...)
		}
	}
	head = append([]llm.Message(nil), head...)

	maxChars := a.ContextWindow * 3
	if maxChars < 12000 {
		maxChars = 12000
	}
	transcript := renderTranscript(head, maxChars)

	resp, err := a.Provider.Chat(ctx, llm.ChatRequest{
		System:   summarizerPrompt,
		Messages: []llm.Message{{Role: "user", Content: "Summarize this conversation:\n\n" + transcript}},
	}, nil)
	if err != nil {
		return err
	}
	a.recordUsage(resp.Usage)
	summary := strings.TrimSpace(resp.Message.Content)
	if summary == "" {
		return errors.New("the model returned an empty summary")
	}

	newMsgs := []llm.Message{{
		Role:    "user",
		Content: "[Summary of the earlier conversation — it was compacted to save context]\n\n" + summary,
	}}
	switch {
	case len(tail) > 0:
		newMsgs = append(newMsgs, llm.Message{Role: "assistant", Content: "Understood. I have the context from the summary and will continue."})
		newMsgs = append(newMsgs, tail...)
	case all:
		newMsgs = append(newMsgs, llm.Message{Role: "assistant", Content: "Understood. I have the context from the summary and am ready to continue."})
	default:
		newMsgs[0].Content += "\n\nContinue working on the task described above."
	}

	before := len(a.Messages)
	oldTitle := firstUserText(head)
	if a.Store != nil {
		title := "Continued: " + oneLine(oldTitle, 50)
		id, cerr := a.Store.CreateSession(title, a.Cwd)
		if cerr == nil {
			a.SessionID = id
			for _, m := range newMsgs {
				_ = a.Store.AppendMessage(id, m)
			}
		}
	}
	a.Messages = newMsgs
	a.ctxTokens = 0
	a.emit(Event{Kind: EvInfo, Text: fmt.Sprintf("Conversation compacted: %d messages → %d (started a new session).", before, len(newMsgs))})
	return nil
}

func lastUserIndex(msgs []llm.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return i
		}
	}
	return -1
}

func firstUserText(msgs []llm.Message) string {
	for _, m := range msgs {
		if m.Role == "user" && !strings.HasPrefix(m.Content, "[Summary of the earlier") {
			return m.Content
		}
	}
	return "session"
}

func renderTranscript(msgs []llm.Message, maxChars int) string {
	var sb strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case "user":
			sb.WriteString("USER: " + m.Content + "\n\n")
		case "assistant":
			if strings.TrimSpace(m.Content) != "" {
				sb.WriteString("ASSISTANT: " + m.Content + "\n")
			}
			for _, tc := range m.ToolCalls {
				sb.WriteString(fmt.Sprintf("[tool call] %s %s\n", tc.Function.Name, oneLine(tc.Function.Arguments, 300)))
			}
			sb.WriteString("\n")
		case "tool":
			out := m.Content
			if len(out) > 1500 {
				out = out[:1500] + "… [truncated]"
			}
			sb.WriteString(fmt.Sprintf("[tool result: %s]\n%s\n\n", m.Name, out))
		}
	}
	s := sb.String()
	if len(s) > maxChars {
		s = "… [earlier part omitted] …\n" + s[len(s)-maxChars:]
	}
	return s
}
