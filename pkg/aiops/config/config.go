// Package config loads the HA support agent's settings from AIOPS_*
// environment variables, overriding the built-in defaults; see
// conf/template-aiops.env.
//
// The defaults name no particular server or model. Without AIOPS_LLM_BASE_URL
// the agent still diagnoses with its rule and correlation tables and only the
// AI inference layer is off.
package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
)

// Output is how the agent asks the LLM server for structured output. Whichever
// it is, the agent validates the answer itself.
type Output string

// Output modes, as the OpenAI Chat Completions response_format names them.
const (
	OutputJSONSchema Output = "json_schema"
	OutputJSONObject Output = "json_object"
	// OutputNone sends no response_format, for servers that reject it.
	OutputNone Output = "none"
)

// reservedBodyKeys are the request fields the agent sets itself. Setting one
// through AIOPS_LLM_EXTRA_BODY would silently change what the agent sends, so
// each has its own option or is not the user's to set.
var reservedBodyKeys = []string{"model", "messages", "response_format", "max_tokens", "temperature", "stream"}

// LLM is the OpenAI-compatible Chat Completions server the AI inference layer
// calls.
type LLM struct {
	// BaseURL is the API root including its version path, such as
	// http://host:8000/v1. Empty turns the AI inference layer off.
	BaseURL string
	// Model is the model ID the server serves. It is required with BaseURL:
	// the agent does not guess which model to call.
	Model string
	// APIKeyFile holds the bearer token. Empty sends no Authorization header.
	APIKeyFile string
	Output     Output
	// ExtraBody is merged into every request body: the place for fields that
	// differ by engine or model, such as turning a model's thinking off.
	ExtraBody   map[string]any
	Timeout     time.Duration
	MaxTokens   int
	Temperature float64
}

// Enabled reports whether an LLM server is configured.
func (l LLM) Enabled() bool { return l.BaseURL != "" }

// Config is the agent's runtime configuration.
type Config struct {
	LLM LLM
	// OutDir is where diagnoses are recorded.
	OutDir   string
	LogLevel string
}

// envPrefix is the prefix of the agent's environment variables.
const envPrefix = "AIOPS_"

// Load reads the configuration from environment variables (AIOPS_*). The
// overrides, keyed by variable name, are values given on the command line in
// place of those variables, and are checked the same way. A value that cannot
// be read is refused rather than replaced by its default.
func Load(overrides map[string]string) (*Config, error) {
	v := viper.New()
	v.SetEnvPrefix(strings.TrimSuffix(envPrefix, "_"))
	v.AutomaticEnv()
	for name, value := range overrides {
		key, ok := strings.CutPrefix(name, envPrefix)
		if !ok {
			return nil, fmt.Errorf("override %q is not an %s variable", name, envPrefix+"*")
		}
		v.Set(strings.ToLower(key), value)
	}

	v.SetDefault("llm_output", string(OutputJSONSchema))
	v.SetDefault("llm_timeout", "30s")
	v.SetDefault("llm_max_tokens", "1024")
	v.SetDefault("llm_temperature", "0")
	v.SetDefault("out_dir", "out")
	v.SetDefault("log_level", "info")

	baseURL, err := parseBaseURL(v.GetString("llm_base_url"))
	if err != nil {
		return nil, err
	}
	model := strings.TrimSpace(v.GetString("llm_model"))
	if baseURL != "" && model == "" {
		return nil, fmt.Errorf("AIOPS_LLM_MODEL is required with AIOPS_LLM_BASE_URL: give the model ID the server lists at %s/models", baseURL)
	}
	output, err := parseOutput(v.GetString("llm_output"))
	if err != nil {
		return nil, err
	}
	extra, err := parseExtraBody(v.GetString("llm_extra_body"))
	if err != nil {
		return nil, err
	}
	timeout, err := time.ParseDuration(v.GetString("llm_timeout"))
	if err != nil || timeout <= 0 {
		return nil, fmt.Errorf("AIOPS_LLM_TIMEOUT must be a positive duration such as 30s, not %q", v.GetString("llm_timeout"))
	}
	maxTokens, err := strconv.Atoi(v.GetString("llm_max_tokens"))
	if err != nil || maxTokens <= 0 {
		return nil, fmt.Errorf("AIOPS_LLM_MAX_TOKENS must be a positive integer, not %q", v.GetString("llm_max_tokens"))
	}
	temperature, err := strconv.ParseFloat(v.GetString("llm_temperature"), 64)
	if err != nil || temperature < 0 || temperature > 2 {
		return nil, fmt.Errorf("AIOPS_LLM_TEMPERATURE must be a number from 0 to 2, not %q", v.GetString("llm_temperature"))
	}

	return &Config{
		LLM: LLM{
			BaseURL:     baseURL,
			Model:       model,
			APIKeyFile:  v.GetString("llm_api_key_file"),
			Output:      output,
			ExtraBody:   extra,
			Timeout:     timeout,
			MaxTokens:   maxTokens,
			Temperature: temperature,
		},
		OutDir:   v.GetString("out_dir"),
		LogLevel: v.GetString("log_level"),
	}, nil
}

// parseBaseURL accepts an empty value (no LLM) or an http(s) URL, returned
// without a trailing slash so that paths can be appended to it.
func parseBaseURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("AIOPS_LLM_BASE_URL must be an http(s) URL such as http://host:8000/v1, not %q", s)
	}
	return strings.TrimRight(s, "/"), nil
}

func parseOutput(s string) (Output, error) {
	switch o := Output(strings.TrimSpace(s)); o {
	case OutputJSONSchema, OutputJSONObject, OutputNone:
		return o, nil
	default:
		return "", fmt.Errorf("AIOPS_LLM_OUTPUT must be json_schema, json_object or none, not %q", s)
	}
}

// parseExtraBody reads a JSON object. Empty means nothing to merge.
func parseExtraBody(s string) (map[string]any, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(s), &body); err != nil || body == nil {
		return nil, fmt.Errorf("AIOPS_LLM_EXTRA_BODY must be a JSON object such as {\"chat_template_kwargs\":{\"enable_thinking\":false}}")
	}
	for _, k := range reservedBodyKeys {
		if _, ok := body[k]; ok {
			return nil, fmt.Errorf("AIOPS_LLM_EXTRA_BODY must not set %q: the agent sets it, through its own option where it has one", k)
		}
	}
	return body, nil
}
