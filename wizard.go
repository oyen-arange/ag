package config

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/huh"

	"github.com/nusagent/nusagent/internal/llm"
)

const otherModel = "__other__"

// RunWizard walks the user through provider selection (official preset or
// custom endpoint), API key entry (masked), model choice and a connection
// test, then saves the profile and makes it active. It returns
// huh.ErrUserAborted if the user cancels.
func RunWizard(cfg *Config) (*Profile, error) {
	for {
		prof, err := collectProfile(cfg)
		if err != nil {
			return nil, err
		}

		fmt.Printf("\n⏳ Testing connection to %s ...\n", prof.BaseURL)
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		perr := llm.Ping(ctx, prof.BaseURL, prof.Key(), prof.Model)
		cancel()

		if perr == nil {
			fmt.Println("✅ Connection OK")
		} else {
			fmt.Printf("❌ Connection failed: %v\n\n", perr)
			var action string
			form := huh.NewForm(huh.NewGroup(
				huh.NewSelect[string]().
					Title("What would you like to do?").
					Options(
						huh.NewOption("Re-enter the details", "retry"),
						huh.NewOption("Save anyway", "save"),
						huh.NewOption("Cancel", "cancel"),
					).
					Value(&action),
			))
			if err := form.Run(); err != nil {
				return nil, err
			}
			switch action {
			case "retry":
				continue
			case "cancel":
				return nil, huh.ErrUserAborted
			}
		}

		cfg.Upsert(*prof)
		if err := cfg.Save(); err != nil {
			return nil, err
		}
		fmt.Printf("💾 Saved profile %q to %s\n", prof.Name, Path())
		return prof, nil
	}
}

func collectProfile(cfg *Config) (*Profile, error) {
	opts := make([]huh.Option[string], 0, len(Presets)+1)
	for _, p := range Presets {
		opts = append(opts, huh.NewOption(p.Name, p.ID))
	}
	opts = append(opts, huh.NewOption("Custom endpoint (OpenAI-compatible / self-hosted / proxy / vLLM / LM Studio)", "custom"))

	choice := Presets[0].ID
	if a := cfg.Active(); a != nil {
		choice = a.Kind
	}
	err := huh.NewForm(huh.NewGroup(
		huh.NewSelect[string]().
			Title("Select a provider").
			Description("↑/↓ to navigate · Enter to select · Ctrl+C to cancel").
			Options(opts...).
			Value(&choice),
	)).Run()
	if err != nil {
		return nil, err
	}

	if choice == "custom" {
		return askCustom(cfg)
	}
	preset, ok := FindPreset(choice)
	if !ok {
		return nil, fmt.Errorf("unknown provider %q", choice)
	}
	return askPreset(cfg, preset)
}

func askPreset(cfg *Config, pr Preset) (*Profile, error) {
	prof := &Profile{Name: pr.ID, Kind: pr.ID, BaseURL: pr.BaseURL}
	existing := cfg.Get(pr.ID)

	if pr.NeedsKey {
		hasSaved := existing != nil && existing.APIKey != ""
		title := "Paste your " + pr.Name + " API key"
		if hasSaved {
			title += " (leave blank to keep the saved key)"
		}
		var key string
		err := huh.NewForm(huh.NewGroup(
			huh.NewInput().
				Title(title).
				Description("Endpoint is filled in automatically: " + pr.BaseURL).
				EchoMode(huh.EchoModePassword).
				Value(&key).
				Validate(func(s string) error {
					if strings.TrimSpace(s) == "" && !hasSaved {
						return errors.New("an API key is required")
					}
					return nil
				}),
		)).Run()
		if err != nil {
			return nil, err
		}
		key = strings.TrimSpace(key)
		if key == "" && hasSaved {
			key = existing.APIKey
		}
		prof.APIKey = key
	}

	models := append([]string(nil), pr.Models...)
	if pr.FetchModels {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		found, err := llm.ListOllamaModels(ctx, pr.BaseURL)
		cancel()
		switch {
		case err != nil:
			fmt.Printf("⚠️  Could not list local models (%v). Is Ollama running?\n", err)
		case len(found) == 0:
			fmt.Println("⚠️  No local models found. Run `ollama pull <model>` first, or type a model ID below.")
		default:
			models = found
		}
	}

	model, err := pickModel("Choose a model for "+pr.Name, models)
	if err != nil {
		return nil, err
	}
	prof.Model = model
	if existing != nil {
		prof.ContextWindow = existing.ContextWindow
	}
	return prof, nil
}

func pickModel(title string, models []string) (string, error) {
	if len(models) > 0 {
		opts := make([]huh.Option[string], 0, len(models)+1)
		for _, m := range models {
			opts = append(opts, huh.NewOption(m, m))
		}
		opts = append(opts, huh.NewOption("Other… (type a model ID manually)", otherModel))
		sel := models[0]
		if err := huh.NewForm(huh.NewGroup(
			huh.NewSelect[string]().Title(title).Options(opts...).Value(&sel),
		)).Run(); err != nil {
			return "", err
		}
		if sel != otherModel {
			return sel, nil
		}
	}
	var typed string
	err := huh.NewForm(huh.NewGroup(
		huh.NewInput().Title("Model ID").Value(&typed).Validate(nonEmpty("model ID")),
	)).Run()
	return strings.TrimSpace(typed), err
}

func askCustom(cfg *Config) (*Profile, error) {
	var base, key, model string
	err := huh.NewForm(huh.NewGroup(
		huh.NewInput().
			Title("Base URL / Endpoint").
			Description("e.g. https://api.proxyku.com/v1 or http://127.0.0.1:1234/v1").
			Value(&base).
			Validate(validURL),
		huh.NewInput().
			Title("API Key").
			Description("Optional for local servers, required if the endpoint needs auth").
			EchoMode(huh.EchoModePassword).
			Value(&key),
		huh.NewInput().
			Title("Model ID").
			Description("Type the model name exactly as the endpoint expects it").
			Value(&model).
			Validate(nonEmpty("model ID")),
	)).Run()
	if err != nil {
		return nil, err
	}

	base = strings.TrimRight(strings.TrimSpace(base), "/")
	prof := &Profile{
		Name:    customName(base),
		Kind:    "custom",
		BaseURL: base,
		APIKey:  strings.TrimSpace(key),
		Model:   strings.TrimSpace(model),
	}
	if existing := cfg.Get(prof.Name); existing != nil {
		if prof.APIKey == "" {
			prof.APIKey = existing.APIKey
		}
		prof.ContextWindow = existing.ContextWindow
	}
	return prof, nil
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

func customName(base string) string {
	u, err := url.Parse(base)
	host := base
	if err == nil && u.Host != "" {
		host = u.Host
	}
	return "custom-" + strings.Trim(nonAlnum.ReplaceAllString(strings.ToLower(host), "-"), "-")
}

func nonEmpty(what string) func(string) error {
	return func(s string) error {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("%s is required", what)
		}
		return nil
	}
}

func validURL(s string) error {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("enter a full URL starting with http:// or https://")
	}
	return nil
}
