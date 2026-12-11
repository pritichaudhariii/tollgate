// Package config loads and validates the gateway's configuration.
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
)

// Config is the whole gateway configuration.
type Config struct {
	Listen           string              `json:"listen"`
	AdminKeySHA256   string              `json:"admin_key_sha256"`
	DefaultMaxTokens int                 `json:"default_max_tokens"`
	MaxBodyBytes     int64               `json:"max_body_bytes"`
	LedgerPath       string              `json:"ledger_path"`
	Providers        map[string]Provider `json:"providers"`
	Models           map[string]Model    `json:"models"`
	Teams            map[string]Team     `json:"teams"`
	Cache            Cache               `json:"cache"`
	Features         Features            `json:"features"`
}

// Provider is one upstream that speaks the OpenAI chat completions API.
type Provider struct {
	BaseURL   string  `json:"base_url"`
	APIKey    string  `json:"api_key"`
	TimeoutMS int     `json:"timeout_ms"`
	Breaker   Breaker `json:"breaker"`
}

// Breaker configures a provider's circuit breaker. Zero failures disables it.
type Breaker struct {
	Failures   int `json:"failures"`
	CooldownMS int `json:"cooldown_ms"`
}

// Model is a name callers use, and the providers that can serve it in order of
// preference.
type Model struct {
	Targets   []Target `json:"targets"`
	MaxPasses int      `json:"max_passes"`
	BackoffMS int      `json:"backoff_ms"`
}

// Target is one provider's model and its price.
type Target struct {
	Provider         string  `json:"provider"`
	Model            string  `json:"model"`
	InputUSDPerMTok  float64 `json:"input_usd_per_mtok"`
	OutputUSDPerMTok float64 `json:"output_usd_per_mtok"`
}

// Team is a group of callers that shares keys, limits and a budget.
type Team struct {
	KeySHA256      []string `json:"key_sha256"`
	Models         []string `json:"models"`
	RequestsPerMin int64    `json:"requests_per_min"`
	TokensPerMin   int64    `json:"tokens_per_min"`
	LimitWindowMS  int      `json:"limit_window_ms"`
	BudgetUSD      float64  `json:"budget_usd"`
	BudgetWindow   string   `json:"budget_window"`
}

// Cache configures the response cache.
type Cache struct {
	Enabled    bool   `json:"enabled"`
	TTLSeconds int    `json:"ttl_seconds"`
	MaxEntries int    `json:"max_entries"`
	Scope      string `json:"scope"`
}

// Features turns individual protections off. Everything is on by default; the
// switches exist so the experiments can measure what each one is worth.
type Features struct {
	NoBreaker   bool `json:"no_breaker"`
	NoCoalesce  bool `json:"no_coalesce"`
	NaiveBudget bool `json:"naive_budget"`
	NoCancel    bool `json:"no_cancel"`
}

// HashKey returns the form in which keys are stored in the configuration.
// The gateway never holds a caller's key, only its SHA-256.
func HashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// Load reads a configuration file. ${NAME} is replaced from the environment, so
// provider keys stay out of the file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var missing []string
	expanded := os.Expand(string(data), func(name string) string {
		value, ok := os.LookupEnv(name)
		if !ok {
			missing = append(missing, name)
		}
		return value
	})
	if len(missing) > 0 {
		return nil, fmt.Errorf("%s: environment variables not set: %s", path, strings.Join(missing, ", "))
	}
	return Parse([]byte(expanded))
}

// Parse decodes and validates a configuration.
func Parse(data []byte) (*Config, error) {
	var c Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c.defaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) defaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.DefaultMaxTokens == 0 {
		c.DefaultMaxTokens = 1024
	}
	if c.MaxBodyBytes == 0 {
		c.MaxBodyBytes = 4 << 20
	}
	for name, p := range c.Providers {
		if p.TimeoutMS == 0 {
			p.TimeoutMS = 60_000
		}
		if p.Breaker.Failures > 0 && p.Breaker.CooldownMS == 0 {
			p.Breaker.CooldownMS = 10_000
		}
		p.BaseURL = strings.TrimRight(p.BaseURL, "/")
		c.Providers[name] = p
	}
	for name, m := range c.Models {
		if m.MaxPasses == 0 {
			m.MaxPasses = 1
		}
		c.Models[name] = m
	}
	for name, t := range c.Teams {
		if t.LimitWindowMS == 0 {
			t.LimitWindowMS = 60_000
		}
		c.Teams[name] = t
	}
	if c.Cache.Enabled {
		if c.Cache.TTLSeconds == 0 {
			c.Cache.TTLSeconds = 300
		}
		if c.Cache.MaxEntries == 0 {
			c.Cache.MaxEntries = 10_000
		}
		if c.Cache.Scope == "" {
			c.Cache.Scope = "team"
		}
	}
}

// Validate reports every problem it finds, not only the first.
func (c *Config) Validate() error {
	var problems []string
	bad := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	if len(c.Providers) == 0 {
		bad("no providers")
	}
	for name, p := range c.Providers {
		if u, err := url.Parse(p.BaseURL); err != nil || u.Scheme == "" || u.Host == "" {
			bad("provider %s: base_url %q is not a URL", name, p.BaseURL)
		}
	}
	if len(c.Models) == 0 {
		bad("no models")
	}
	for name, m := range c.Models {
		if len(m.Targets) == 0 {
			bad("model %s: no targets", name)
		}
		for i, t := range m.Targets {
			if _, ok := c.Providers[t.Provider]; !ok {
				bad("model %s target %d: unknown provider %q", name, i, t.Provider)
			}
			if t.Model == "" {
				bad("model %s target %d: model is required", name, i)
			}
			if t.InputUSDPerMTok < 0 || t.OutputUSDPerMTok < 0 {
				bad("model %s target %d: prices cannot be negative", name, i)
			}
		}
	}
	if len(c.Teams) == 0 {
		bad("no teams")
	}
	owner := map[string]string{}
	for name, t := range c.Teams {
		if len(t.KeySHA256) == 0 {
			bad("team %s: no keys", name)
		}
		for _, k := range t.KeySHA256 {
			if len(k) != 64 || strings.Trim(k, "0123456789abcdef") != "" {
				bad("team %s: key_sha256 must be 64 lower-case hex characters", name)
			} else if other, taken := owner[k]; taken {
				bad("teams %s and %s share a key", other, name)
			}
			owner[k] = name
		}
		for _, model := range t.Models {
			if _, ok := c.Models[model]; !ok {
				bad("team %s: unknown model %q", name, model)
			}
		}
		if t.BudgetWindow != "" && t.BudgetWindow != "day" && t.BudgetWindow != "month" {
			bad("team %s: budget_window must be \"day\" or \"month\"", name)
		}
		if t.BudgetUSD < 0 || t.RequestsPerMin < 0 || t.TokensPerMin < 0 {
			bad("team %s: limits cannot be negative", name)
		}
	}
	if c.Cache.Enabled && c.Cache.Scope != "team" && c.Cache.Scope != "global" {
		bad("cache.scope must be \"team\" or \"global\"")
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("config: %s", strings.Join(problems, "; "))
}
