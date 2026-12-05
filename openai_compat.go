package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// OpenAICompat talks to any server that implements POST {base}/chat/completions
// with SSE streaming and OpenAI-style tool calling (OpenAI, OpenRouter, Groq,
// DeepSeek, Gemini's OpenAI endpoint, Anthropic's compat endpoint, Ollama,
// vLLM, LM Studio, LiteLLM proxies, ...).
type OpenAICompat struct {
	label   string
	baseURL string
	apiKey  string
	model   string
	client  *http.Client
}

// NewOpenAICompat builds a client. label is only used for usage bookkeeping.
func NewOpenAICompat(label, baseURL, apiKey, model string) *OpenAICompat {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 180 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          10,
	}
	return &OpenAICompat{
		label:   label,
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		model:   model,
		client:  &http.Client{Transport: tr}, // no global timeout: streams can be long
	}
}

func (c *OpenAICompat) Name() string       { return c.label }
func (c *OpenAICompat) Model() string      { return c.model }
func (c *OpenAICompat) SetModel(m string)  { c.model = m }

// APIError is returned for non-2xx responses.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	msg := extractMessage(e.Body)
	if len(msg) > 600 {
		msg = msg[:600] + "…"
	}
	return fmt.Sprintf("API error %d: %s", e.Status, msg)
}

func extractMessage(body string) string {
	var v struct {
		Error   any    `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(body), &v) == nil {
		if s := errString(v.Error); s != "" {
			return s
		}
		if v.Message != "" {
			return v.Message
		}
	}
	return strings.TrimSpace(body)
}

func errString(e any) string {
	switch t := e.(type) {
	case nil:
		return ""
	case string:
		return t
	case map[string]any:
		if m, ok := t["message"].(string); ok {
			return m
		}
	}
	return fmt.Sprint(e)
}

func setHeaders(r *http.Request, baseURL, apiKey string) {
	r.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		r.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if strings.Contains(baseURL, "api.anthropic.com") {
		r.Header.Set("x-api-key", apiKey)
		r.Header.Set("anthropic-version", "2023-06-01")
	}
	if strings.Contains(baseURL, "openrouter.ai") {
		r.Header.Set("X-Title", "NUSagent")
		r.Header.Set("HTTP-Referer", "https://github.com/nusagent/nusagent")
	}
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type apiRequest struct {
	Model         string         `json:"model"`
	Messages      []Message      `json:"messages"`
	Tools         []ToolSpec     `json:"tools,omitempty"`
	Stream        bool           `json:"stream"`
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Chat implements Provider.
func (c *OpenAICompat) Chat(ctx context.Context, req ChatRequest, onDelta func(string)) (*ChatResponse, error) {
	msgs := make([]Message, 0, len(req.Messages)+1)
	if req.System != "" {
		msgs = append(msgs, Message{Role: "system", Content: req.System})
	}
	msgs = append(msgs, req.Messages...)

	includeUsage := true
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		ar := apiRequest{Model: c.model, Messages: msgs, Tools: req.Tools, Stream: true}
		if includeUsage {
			ar.StreamOptions = &streamOptions{IncludeUsage: true}
		}
		payload, err := json.Marshal(ar)
		if err != nil {
			return nil, err
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		setHeaders(httpReq, c.baseURL, c.apiKey)
		httpReq.Header.Set("Accept", "text/event-stream")

		resp, err := c.client.Do(httpReq)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			if serr := sleepCtx(ctx, time.Duration(1<<attempt)*time.Second); serr != nil {
				return nil, serr
			}
			continue
		}
		if resp.StatusCode == http.StatusOK {
			defer resp.Body.Close()
			return parseStream(resp.Body, req.System, req.Messages, onDelta)
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		resp.Body.Close()
		apiErr := &APIError{Status: resp.StatusCode, Body: string(b)}
		lastErr = apiErr
		switch {
		case resp.StatusCode == http.StatusBadRequest && includeUsage:
			// Some servers reject stream_options; retry once without it.
			includeUsage = false
			continue
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			if serr := sleepCtx(ctx, time.Duration(2<<attempt)*time.Second); serr != nil {
				return nil, serr
			}
			continue
		}
		return nil, apiErr
	}
	return nil, lastErr
}

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage"`
	Error any    `json:"error"`
}

type fullResponse struct {
	Choices []struct {
		Message struct {
			Content   string     `json:"content"`
			ToolCalls []ToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage"`
	Error any    `json:"error"`
}

func finalizeUsage(u *Usage, system string, msgs []Message, out Message) Usage {
	if u != nil && (u.PromptTokens+u.CompletionTokens+u.TotalTokens) > 0 {
		res := *u
		if res.TotalTokens == 0 {
			res.TotalTokens = res.PromptTokens + res.CompletionTokens
		}
		return res
	}
	p := EstimateTokens(system, msgs)
	cmp := EstimateTokens("", []Message{out})
	return Usage{PromptTokens: p, CompletionTokens: cmp, TotalTokens: p + cmp, Estimated: true}
}

func parseStream(r io.Reader, system string, msgs []Message, onDelta func(string)) (*ChatResponse, error) {
	reader := bufio.NewReaderSize(r, 256*1024)

	var content strings.Builder
	var order []*ToolCall
	byKey := map[int]*ToolCall{}
	nextKey := 0
	var usage *Usage
	finish := ""
	sawSSE := false

	handle := func(line string) (stop bool, err error) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, ":") {
			return false, nil
		}
		if !strings.HasPrefix(trimmed, "data:") {
			return false, nil
		}
		sawSSE = true
		payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
		if payload == "[DONE]" {
			return true, nil
		}
		var ch streamChunk
		if json.Unmarshal([]byte(payload), &ch) != nil {
			return false, nil
		}
		if ch.Error != nil {
			return true, fmt.Errorf("stream error: %s", errString(ch.Error))
		}
		if ch.Usage != nil {
			usage = ch.Usage
		}
		for _, choice := range ch.Choices {
			if choice.Delta.Content != "" {
				content.WriteString(choice.Delta.Content)
				if onDelta != nil {
					onDelta(choice.Delta.Content)
				}
			}
			for _, tc := range choice.Delta.ToolCalls {
				key := tc.Index
				cur, ok := byKey[key]
				// Some backends (e.g. Gemini) omit the index, so parallel calls
				// all arrive as index 0 with different IDs.
				if ok && tc.ID != "" && cur.ID != "" && tc.ID != cur.ID {
					nextKey++
					key = 1000 + nextKey
					ok = false
				}
				if !ok {
					cur = &ToolCall{Type: "function"}
					byKey[key] = cur
					order = append(order, cur)
				}
				if tc.ID != "" {
					cur.ID = tc.ID
				}
				if tc.Function.Name != "" {
					cur.Function.Name = tc.Function.Name
				}
				cur.Function.Arguments += tc.Function.Arguments
			}
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				finish = *choice.FinishReason
			}
		}
		return false, nil
	}

	for {
		line, err := reader.ReadString('\n')
		if !sawSSE && strings.HasPrefix(strings.TrimSpace(line), "{") {
			// The server ignored "stream": true and sent a plain JSON body.
			rest, _ := io.ReadAll(reader)
			return parseFull([]byte(line+string(rest)), system, msgs, onDelta)
		}
		if line != "" {
			stop, herr := handle(line)
			if herr != nil {
				return nil, herr
			}
			if stop {
				break
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}

	out := Message{Role: "assistant", Content: content.String()}
	for i, tc := range order {
		if tc.Function.Name == "" {
			continue
		}
		if tc.ID == "" {
			tc.ID = fmt.Sprintf("call_%d", i)
		}
		if strings.TrimSpace(tc.Function.Arguments) == "" {
			tc.Function.Arguments = "{}"
		}
		out.ToolCalls = append(out.ToolCalls, *tc)
	}
	if out.Content == "" && len(out.ToolCalls) == 0 && finish == "" {
		return nil, errors.New("empty response from provider")
	}
	return &ChatResponse{Message: out, Usage: finalizeUsage(usage, system, msgs, out), FinishReason: finish}, nil
}

func parseFull(body []byte, system string, msgs []Message, onDelta func(string)) (*ChatResponse, error) {
	var fr fullResponse
	if err := json.Unmarshal(body, &fr); err != nil {
		return nil, fmt.Errorf("unexpected response: %s", strings.TrimSpace(string(body)))
	}
	if fr.Error != nil {
		return nil, fmt.Errorf("provider error: %s", errString(fr.Error))
	}
	if len(fr.Choices) == 0 {
		return nil, errors.New("provider returned no choices")
	}
	ch := fr.Choices[0]
	out := Message{Role: "assistant", Content: ch.Message.Content}
	for i, tc := range ch.Message.ToolCalls {
		if tc.ID == "" {
			tc.ID = fmt.Sprintf("call_%d", i)
		}
		tc.Type = "function"
		if strings.TrimSpace(tc.Function.Arguments) == "" {
			tc.Function.Arguments = "{}"
		}
		out.ToolCalls = append(out.ToolCalls, tc)
	}
	if onDelta != nil && out.Content != "" {
		onDelta(out.Content)
	}
	return &ChatResponse{Message: out, Usage: finalizeUsage(fr.Usage, system, msgs, out), FinishReason: ch.FinishReason}, nil
}

// Ping verifies that the endpoint is reachable and the credentials work. It
// first tries GET /models; if that fails for any reason it falls back to a
// tiny chat completion, which is the only call every backend must support.
func Ping(ctx context.Context, baseURL, apiKey, model string) error {
	base := strings.TrimRight(baseURL, "/")
	client := &http.Client{Timeout: 25 * time.Second}

	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models", nil); err == nil {
		setHeaders(req, base, apiKey)
		if resp, err := client.Do(req); err == nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			if resp.StatusCode/100 == 2 {
				return nil
			}
		}
	}

	payload, _ := json.Marshal(map[string]any{
		"model":    model,
		"messages": []Message{{Role: "user", Content: "Reply with the single word: ok"}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	setHeaders(req, base, apiKey)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach %s: %w", base, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode/100 != 2 {
		return &APIError{Status: resp.StatusCode, Body: string(b)}
	}
	return nil
}

// ListOllamaModels returns the locally installed models via GET /api/tags.
// baseURL is the OpenAI-compatible URL (".../v1"); the suffix is stripped.
func ListOllamaModels(ctx context.Context, baseURL string) ([]string, error) {
	root := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+"/api/tags", nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ollama returned HTTP %d", resp.StatusCode)
	}
	var out struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(out.Models))
	for _, m := range out.Models {
		names = append(names, m.Name)
	}
	return names, nil
}
