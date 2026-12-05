// Package config manages ~/.nusagent/config.json, provider presets and the
// interactive setup wizard.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/nusagent/nusagent/internal/llm"
)

// Profile is one saved provider configuration.
type Profile struct {
	Name          string `json:"name"`
	Kind          string `json:"provider"` // preset ID or "custom"
	BaseURL       string `json:"base_url"`
	APIKey        string `json:"api_key,omitempty"`
	Model         string `json:"model"`
	ContextWindow int    `json:"context_window,omitempty"` // optional override
}

// Config is the on-disk configuration.
type Config struct {
	ActiveName string           `json:"active"`
	Profiles   []Profile        `json:"profiles"`
	Pricing    map[string]Price `json:"pricing,omitempty"` // model-substring -> USD per 1M tokens
}

// Dir returns the data directory (~/.nusagent, or $NUSAGENT_HOME).
func Dir() string {
	if d := os.Getenv("NUSAGENT_HOME"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".nusagent")
}

// Path returns the config file path.
func Path() string { return filepath.Join(Dir(), "config.json") }

// Exists reports whether a config file is present.
func Exists() bool {
	_, err := os.Stat(Path())
	return err == nil
}

// Load reads the config. A missing file yields an empty config, not an error.
func Load() (*Config, error) {
	b, err := os.ReadFile(Path())
	if errors.Is(err, os.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", Path(), err)
	}
	return &c, nil
}

// Save writes the config atomically with 0600 permissions (it holds API keys).
func (c *Config) Save() error {
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := Path() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, Path())
}

// Get returns the profile with the given name.
func (c *Config) Get(name string) *Profile {
	for i := range c.Profiles {
		if c.Profiles[i].Name == name {
			return &c.Profiles[i]
		}
	}
	return nil
}

// Active returns the active profile, or nil if none is configured.
func (c *Config) Active() *Profile {
	if p := c.Get(c.ActiveName); p != nil {
		return p
	}
	if len(c.Profiles) > 0 {
		return &c.Profiles[0]
	}
	return nil
}

// Upsert inserts or replaces a profile (matched by name) and makes it active.
func (c *Config) Upsert(p Profile) {
	if existing := c.Get(p.Name); existing != nil {
		*existing = p
	} else {
		c.Profiles = append(c.Profiles, p)
	}
	c.ActiveName = p.Name
}

// Key returns the API key, falling back to $NUSAGENT_API_KEY.
func (p Profile) Key() string {
	if p.APIKey != "" {
		return p.APIKey
	}
	return os.Getenv("NUSAGENT_API_KEY")
}

// NewClient builds the LLM client for this profile.
func (p Profile) NewClient() llm.Provider {
	return llm.NewOpenAICompat(p.Kind, p.BaseURL, p.Key(), p.Model)
}
