package config

import "strings"

// Preset describes an official provider whose endpoint is filled in
// automatically by the setup wizard.
type Preset struct {
	ID          string
	Name        string
	BaseURL     string
	Models      []string // recommended models (a free-text "other" entry is always offered)
	NeedsKey    bool
	FetchModels bool // list models dynamically (Ollama: GET /api/tags)
}

// Presets is the registry of official providers shown in the wizard.
// Model IDs change often: users can always type any model ID manually, and
// /model <id> works at any time inside the TUI.
var Presets = []Preset{
	{
		ID: "openai", Name: "OpenAI", NeedsKey: true,
		BaseURL: "https://api.openai.com/v1",
		Models:  []string{"gpt-4o", "o3-mini", "gpt-4.1"},
	},
	{
		ID: "anthropic", Name: "Anthropic (Claude)", NeedsKey: true,
		BaseURL: "https://api.anthropic.com/v1",
		Models:  []string{"claude-3-7-sonnet-latest", "claude-3-5-haiku-latest"},
	},
	{
		ID: "gemini", Name: "Google Gemini", NeedsKey: true,
		BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai",
		Models:  []string{"gemini-2.5-pro", "gemini-2.5-flash"},
	},
	{
		ID: "openrouter", Name: "OpenRouter", NeedsKey: true,
		BaseURL: "https://openrouter.ai/api/v1",
		Models:  []string{"anthropic/claude-3.7-sonnet", "deepseek/deepseek-r1", "google/gemini-2.5-pro"},
	},
	{
		ID: "deepseek", Name: "DeepSeek", NeedsKey: true,
		BaseURL: "https://api.deepseek.com/v1",
		Models:  []string{"deepseek-chat", "deepseek-reasoner"},
	},
	{
		ID: "groq", Name: "Groq", NeedsKey: true,
		BaseURL: "https://api.groq.com/openai/v1",
		Models:  []string{"llama-3.3-70b-versatile", "deepseek-r1-distill-llama-70b"},
	},
	{
		ID: "ollama", Name: "Ollama (Local - no API key)", NeedsKey: false, FetchModels: true,
		BaseURL: "http://localhost:11434/v1",
	},
}

// FindPreset returns the preset with the given ID.
func FindPreset(id string) (Preset, bool) {
	for _, p := range Presets {
		if p.ID == id {
			return p, true
		}
	}
	return Preset{}, false
}

// Price is expressed in USD per 1M tokens.
type Price struct {
	In  float64 `json:"in"`
	Out float64 `json:"out"`
}

type priceRule struct {
	Match string
	P     Price
}

// defaultPricing is matched by case-insensitive substring, first hit wins, so
// more specific names must come first. Values are public list prices at the
// time of writing and only used for *estimates*; override or extend them in
// config.json under "pricing". Unknown / local models cost 0.
var defaultPricing = []priceRule{
	{"gpt-4o-mini", Price{0.15, 0.60}},
	{"gpt-4o", Price{2.50, 10.00}},
	{"gpt-4.1-mini", Price{0.40, 1.60}},
	{"gpt-4.1-nano", Price{0.10, 0.40}},
	{"gpt-4.1", Price{2.00, 8.00}},
	{"o3-mini", Price{1.10, 4.40}},
	{"claude-3-5-haiku", Price{0.80, 4.00}},
	{"claude-3.5-haiku", Price{0.80, 4.00}},
	{"claude-3-7-sonnet", Price{3.00, 15.00}},
	{"claude-3.7-sonnet", Price{3.00, 15.00}},
	{"claude-sonnet", Price{3.00, 15.00}},
	{"claude-opus", Price{15.00, 75.00}},
	{"claude-haiku", Price{0.80, 4.00}},
	{"gemini-2.5-pro", Price{1.25, 10.00}},
	{"gemini-2.5-flash", Price{0.30, 2.50}},
	{"deepseek-reasoner", Price{0.55, 2.19}},
	{"deepseek-chat", Price{0.27, 1.10}},
	{"deepseek-r1-distill", Price{0.75, 0.99}},
	{"deepseek-r1", Price{0.55, 2.19}},
	{"llama-3.3-70b", Price{0.59, 0.79}},
}

// EstimateCost returns an estimated USD cost. overrides (from config.json)
// take precedence over the built-in table; the longest matching key wins.
func EstimateCost(model string, prompt, completion int, overrides map[string]Price) float64 {
	m := strings.ToLower(model)
	var price Price
	found := false

	bestLen := 0
	for k, v := range overrides {
		lk := strings.ToLower(k)
		if lk != "" && strings.Contains(m, lk) && len(lk) > bestLen {
			price, found, bestLen = v, true, len(lk)
		}
	}
	if !found {
		for _, r := range defaultPricing {
			if strings.Contains(m, r.Match) {
				price, found = r.P, true
				break
			}
		}
	}
	if !found {
		return 0
	}
	return (float64(prompt)*price.In + float64(completion)*price.Out) / 1_000_000
}

type ctxRule struct {
	Match string
	Size  int
}

var contextWindows = []ctxRule{
	{"gpt-4.1", 1_000_000},
	{"gpt-4o", 128_000},
	{"o3", 200_000},
	{"claude", 200_000},
	{"gemini", 1_000_000},
	{"deepseek", 64_000},
	{"llama-3.3", 128_000},
}

// ContextWindowFor returns the model's context window in tokens. A positive
// override (profile.context_window) wins; unknown models default to 32k, a
// conservative choice that also suits most local models.
func ContextWindowFor(model string, override int) int {
	if override > 0 {
		return override
	}
	m := strings.ToLower(model)
	for _, r := range contextWindows {
		if strings.Contains(m, r.Match) {
			return r.Size
		}
	}
	return 32_000
}
