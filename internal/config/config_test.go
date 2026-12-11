package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const valid = `{
  "providers": {"primary": {"base_url": "https://api.example.com/v1/", "api_key": "${TEST_PROVIDER_KEY}", "breaker": {"failures": 5}}},
  "models": {"fast": {"targets": [{"provider": "primary", "model": "small", "input_usd_per_mtok": 0.15, "output_usd_per_mtok": 0.6}]}},
  "teams": {"search": {"key_sha256": ["` + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" + `"], "models": ["fast"], "budget_usd": 5, "budget_window": "day"}},
  "cache": {"enabled": true}
}`

func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tollgate.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadAppliesDefaultsAndEnvironment(t *testing.T) {
	t.Setenv("TEST_PROVIDER_KEY", "sk-from-env")
	c, err := Load(write(t, valid))
	if err != nil {
		t.Fatal(err)
	}
	p := c.Providers["primary"]
	if p.APIKey != "sk-from-env" || p.BaseURL != "https://api.example.com/v1" || p.TimeoutMS != 60_000 || p.Breaker.CooldownMS != 10_000 {
		t.Fatalf("provider %+v", p)
	}
	if c.Listen != ":8080" || c.DefaultMaxTokens != 1024 || c.Models["fast"].MaxPasses != 1 ||
		c.Teams["search"].LimitWindowMS != 60_000 || c.Cache.Scope != "team" || c.Cache.TTLSeconds != 300 {
		t.Fatalf("defaults not applied: %+v", c)
	}
}

func TestLoadNamesMissingEnvironment(t *testing.T) {
	os.Unsetenv("TEST_PROVIDER_KEY")
	if _, err := Load(write(t, valid)); err == nil || !strings.Contains(err.Error(), "TEST_PROVIDER_KEY") {
		t.Fatalf("err = %v, want it to name the missing variable", err)
	}
	if _, err := Load(filepath.Join(t.TempDir(), "absent.json")); err == nil {
		t.Fatal("a missing file is an error")
	}
}

func TestValidateReportsEveryProblem(t *testing.T) {
	_, err := Parse([]byte(`{
	  "providers": {"p": {"base_url": "not a url"}},
	  "models": {"m": {"targets": [{"provider": "ghost", "model": "", "input_usd_per_mtok": -1}]}, "empty": {"targets": []}},
	  "teams": {
	    "a": {"key_sha256": ["short"], "models": ["nope"], "budget_window": "year", "budget_usd": -1},
	    "b": {"key_sha256": []},
	    "c": {"key_sha256": ["` + strings.Repeat("ab", 32) + `"]},
	    "d": {"key_sha256": ["` + strings.Repeat("ab", 32) + `"]}
	  },
	  "cache": {"enabled": true, "scope": "galaxy"}
	}`))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{
		"base_url", "unknown provider \"ghost\"", "model is required", "prices cannot be negative",
		"model empty: no targets", "64 lower-case hex", "unknown model \"nope\"", "budget_window",
		"limits cannot be negative", "team b: no keys", "share a key", "cache.scope",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in: %v", want, err)
		}
	}
}

func TestParseRejectsUnknownFieldsAndEmptyConfig(t *testing.T) {
	if _, err := Parse([]byte(`{"providerz": {}}`)); err == nil || !strings.Contains(err.Error(), "providerz") {
		t.Fatalf("a typo in a field name must not be silently ignored: %v", err)
	}
	_, err := Parse([]byte(`{}`))
	if err == nil || !strings.Contains(err.Error(), "no providers") || !strings.Contains(err.Error(), "no teams") {
		t.Fatalf("empty config: %v", err)
	}
}

func TestHashKey(t *testing.T) {
	if got := HashKey("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal(got)
	}
}
