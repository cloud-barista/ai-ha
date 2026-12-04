package config

import (
	"strings"
	"testing"
	"time"
)

var allVars = []string{
	"AIOPS_LLM_BASE_URL", "AIOPS_LLM_MODEL", "AIOPS_LLM_API_KEY_FILE", "AIOPS_LLM_OUTPUT",
	"AIOPS_LLM_EXTRA_BODY", "AIOPS_LLM_TIMEOUT", "AIOPS_LLM_MAX_TOKENS", "AIOPS_LLM_TEMPERATURE",
	"AIOPS_OUT_DIR", "AIOPS_LOG_LEVEL",
}

// clearEnv keeps the developer's own AIOPS_* settings out of a test. viper
// reads an empty variable as unset.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, name := range allVars {
		t.Setenv(name, "")
	}
}

// The defaults name no server, so an agent nobody configured diagnoses
// without the AI inference layer instead of calling somewhere unexpected.
func TestLoadDefaultsLeaveTheLLMOff(t *testing.T) {
	clearEnv(t)
	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.LLM.Enabled() {
		t.Errorf("LLM enabled with base URL %q, want off", cfg.LLM.BaseURL)
	}
	if cfg.LLM.Output != OutputJSONSchema || cfg.LLM.Timeout != 30*time.Second ||
		cfg.LLM.MaxTokens != 1024 || cfg.LLM.Temperature != 0 || cfg.LLM.ExtraBody != nil {
		t.Errorf("LLM defaults = %+v", cfg.LLM)
	}
	if cfg.OutDir != "out" || cfg.LogLevel != "info" {
		t.Errorf("OutDir = %q, LogLevel = %q", cfg.OutDir, cfg.LogLevel)
	}
}

func TestLoadReadsEveryOption(t *testing.T) {
	clearEnv(t)
	t.Setenv("AIOPS_LLM_BASE_URL", "http://llm.example:8000/v1/")
	t.Setenv("AIOPS_LLM_MODEL", "some-model")
	t.Setenv("AIOPS_LLM_API_KEY_FILE", "/run/secrets/llm-key")
	t.Setenv("AIOPS_LLM_OUTPUT", "json_object")
	t.Setenv("AIOPS_LLM_EXTRA_BODY", `{"chat_template_kwargs":{"enable_thinking":false}}`)
	t.Setenv("AIOPS_LLM_TIMEOUT", "45s")
	t.Setenv("AIOPS_LLM_MAX_TOKENS", "512")
	t.Setenv("AIOPS_LLM_TEMPERATURE", "0.2")
	t.Setenv("AIOPS_OUT_DIR", "/tmp/aiops")
	t.Setenv("AIOPS_LOG_LEVEL", "debug")

	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	l := cfg.LLM
	if l.BaseURL != "http://llm.example:8000/v1" {
		t.Errorf("BaseURL = %q, want the trailing slash trimmed", l.BaseURL)
	}
	if l.Model != "some-model" || l.APIKeyFile != "/run/secrets/llm-key" || l.Output != OutputJSONObject ||
		l.Timeout != 45*time.Second || l.MaxTokens != 512 || l.Temperature != 0.2 {
		t.Errorf("LLM = %+v", l)
	}
	kwargs, ok := l.ExtraBody["chat_template_kwargs"].(map[string]any)
	if !ok || kwargs["enable_thinking"] != false {
		t.Errorf("ExtraBody = %v", l.ExtraBody)
	}
	if cfg.OutDir != "/tmp/aiops" || cfg.LogLevel != "debug" {
		t.Errorf("OutDir = %q, LogLevel = %q", cfg.OutDir, cfg.LogLevel)
	}
}

// A value that cannot be read is refused, naming the variable, rather than
// quietly replaced by its default.
func TestLoadRefusesWhatItCannotRead(t *testing.T) {
	cases := []struct{ name, value string }{
		{"AIOPS_LLM_BASE_URL", "llm.example:8000"},
		{"AIOPS_LLM_BASE_URL", "ftp://llm.example/v1"},
		{"AIOPS_LLM_MODEL", ""},
		{"AIOPS_LLM_OUTPUT", "yaml"},
		{"AIOPS_LLM_EXTRA_BODY", `{"chat_template_kwargs":`},
		{"AIOPS_LLM_EXTRA_BODY", `["not", "an", "object"]`},
		{"AIOPS_LLM_EXTRA_BODY", `{"model":"other"}`},
		{"AIOPS_LLM_EXTRA_BODY", `{"messages":[]}`},
		{"AIOPS_LLM_TIMEOUT", "30"},
		{"AIOPS_LLM_TIMEOUT", "-1s"},
		{"AIOPS_LLM_MAX_TOKENS", "many"},
		{"AIOPS_LLM_MAX_TOKENS", "0"},
		{"AIOPS_LLM_TEMPERATURE", "warm"},
		{"AIOPS_LLM_TEMPERATURE", "3"},
	}
	for _, tc := range cases {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			// A valid LLM setting, so that the value under test is the only
			// thing wrong.
			clearEnv(t)
			t.Setenv("AIOPS_LLM_BASE_URL", "http://llm.example:8000/v1")
			t.Setenv("AIOPS_LLM_MODEL", "some-model")
			t.Setenv(tc.name, tc.value)
			_, err := Load(nil)
			if err == nil {
				t.Fatal("loaded, want an error")
			}
			if !strings.Contains(err.Error(), tc.name) {
				t.Errorf("error %q does not name %s", err, tc.name)
			}
		})
	}
}

// A command-line value takes the place of its variable and is checked the
// same way.
func TestLoadTakesOverrides(t *testing.T) {
	clearEnv(t)
	t.Setenv("AIOPS_LLM_TIMEOUT", "45s")
	cfg, err := Load(map[string]string{
		"AIOPS_LLM_BASE_URL": "http://llm.example:8000/v1",
		"AIOPS_LLM_MODEL":    "some-model",
		"AIOPS_LLM_TIMEOUT":  "5s",
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.LLM.BaseURL != "http://llm.example:8000/v1" || cfg.LLM.Model != "some-model" || cfg.LLM.Timeout != 5*time.Second {
		t.Errorf("LLM = %+v", cfg.LLM)
	}

	if _, err := Load(map[string]string{"AIOPS_LLM_BASE_URL": "http://llm.example:8000/v1"}); err == nil ||
		!strings.Contains(err.Error(), "AIOPS_LLM_MODEL") {
		t.Errorf("a base URL without a model: err = %v", err)
	}
	if _, err := Load(map[string]string{"AIOPS_LLM_TIMEOUT": "soon"}); err == nil {
		t.Error("loaded an unreadable override")
	}
	if _, err := Load(map[string]string{"LLM_TIMEOUT": "5s"}); err == nil {
		t.Error("loaded an override without the AIOPS_ prefix")
	}
}
