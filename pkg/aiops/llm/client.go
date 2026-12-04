// Package llm calls an OpenAI-compatible Chat Completions server for the AI
// inference layer. It carries a request there and the answer back, absorbing
// the differences between engines that need no option; whether the answer
// holds is the diagnosis's to judge (pkg/aiops/diag).
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"strings"

	"github.com/cloud-barista/ai-ha/pkg/aiops/config"
)

// maxAnswer bounds how much of a server's answer is read.
const maxAnswer = 4 << 20

// thinkEnd closes the thinking block a model without a reasoning parser
// leaves in its content.
const thinkEnd = "</think>"

// Request is one chat completion to ask for.
type Request struct {
	System string
	User   string
	// Schema is the answer's JSON schema, sent as response_format when the
	// output mode is json_schema. SchemaName names it there.
	SchemaName string
	Schema     map[string]any
}

// Reply is a server's answer.
type Reply struct {
	// Content is the answer, without the model's thinking and, unless the
	// server held it to a schema, without a code fence around it.
	Content string
	// FinishReason is why the model stopped: "length" means it ran out of
	// tokens and the content is cut short.
	FinishReason string
	// Thought reports whether the model thought before answering, in a
	// reasoning field or a <think> block. The thinking is discarded.
	Thought          bool
	PromptTokens     int
	CompletionTokens int
}

// Model is a model the server serves.
type Model struct {
	ID string `json:"id"`
	// MaxModelLen is the context length, where the server says (vLLM does).
	MaxModelLen int `json:"max_model_len,omitempty"`
}

// StatusError is a server's refusal of a request.
type StatusError struct {
	Path string
	Code int
	// Body is the start of what the server said.
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s answered %d: %s", e.Path, e.Code, e.Body)
}

// Client calls one server with one model.
type Client struct {
	cfg    config.LLM
	apiKey string
	http   *http.Client
}

// New returns a client for the configured server, reading its API key file.
func New(cfg config.LLM) (*Client, error) {
	if !cfg.Enabled() {
		return nil, errors.New("no LLM server is configured: set AIOPS_LLM_BASE_URL and AIOPS_LLM_MODEL")
	}
	c := &Client{cfg: cfg, http: &http.Client{}}
	if cfg.APIKeyFile != "" {
		data, err := os.ReadFile(cfg.APIKeyFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read AIOPS_LLM_API_KEY_FILE: %w", err)
		}
		c.apiKey = strings.TrimSpace(string(data))
		if c.apiKey == "" {
			return nil, fmt.Errorf("AIOPS_LLM_API_KEY_FILE %s holds no key", cfg.APIKeyFile)
		}
	}
	return c, nil
}

// Model returns the model ID the client asks for.
func (c *Client) Model() string { return c.cfg.Model }

// Complete asks for one chat completion, giving up after the configured
// timeout with an error that wraps context.DeadlineExceeded.
func (c *Client) Complete(ctx context.Context, req Request) (*Reply, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	body, err := json.Marshal(c.body(req))
	if err != nil {
		return nil, fmt.Errorf("failed to encode the request: %w", err)
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
				// Engines with a reasoning parser return the thinking apart
				// from the answer, under one of these names.
				Reasoning        string `json:"reasoning"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := c.do(ctx, http.MethodPost, "/chat/completions", body, &resp); err != nil {
		return nil, err
	}
	if len(resp.Choices) == 0 {
		return nil, errors.New("/chat/completions answered with no choices")
	}
	ch := resp.Choices[0]
	content, inline := stripThinking(ch.Message.Content)
	if c.cfg.Output != config.OutputJSONSchema {
		content = stripFence(content)
	}
	return &Reply{
		Content:          content,
		FinishReason:     ch.FinishReason,
		Thought:          inline || ch.Message.Reasoning != "" || ch.Message.ReasoningContent != "",
		PromptTokens:     resp.Usage.PromptTokens,
		CompletionTokens: resp.Usage.CompletionTokens,
	}, nil
}

// Models lists the models the server serves.
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	var resp struct {
		Data []Model `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/models", nil, &resp); err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// body builds a request body: the extra fields first, so that the agent's own
// always win (config refuses extra fields that would collide with them).
func (c *Client) body(req Request) map[string]any {
	b := make(map[string]any, len(c.cfg.ExtraBody)+6)
	maps.Copy(b, c.cfg.ExtraBody)
	b["model"] = c.cfg.Model
	b["messages"] = []map[string]string{
		{"role": "system", "content": req.System},
		{"role": "user", "content": req.User},
	}
	b["max_tokens"] = c.cfg.MaxTokens
	b["temperature"] = c.cfg.Temperature
	b["stream"] = false
	switch c.cfg.Output {
	case config.OutputJSONSchema:
		b["response_format"] = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   req.SchemaName,
				"schema": req.Schema,
				"strict": true,
			},
		}
	case config.OutputJSONObject:
		b["response_format"] = map[string]any{"type": "json_object"}
	case config.OutputNone:
	}
	return b
}

// do sends a request and decodes a 200 answer into out.
func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+path, rd)
	if err != nil {
		return fmt.Errorf("failed to build the request to %s: %w", path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("failed to call %s: %w", path, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return fmt.Errorf("failed to read the answer to %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return &StatusError{Path: path, Code: resp.StatusCode, Body: snippet(data)}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("the answer to %s is not OpenAI-compatible JSON: %w", path, err)
	}
	return nil
}

// stripThinking drops a thinking block left in the content, reporting
// whether there was one. A model may open the block in the prompt's template
// and only close it in its answer, so everything up to the last closing tag
// goes.
func stripThinking(s string) (string, bool) {
	if i := strings.LastIndex(s, thinkEnd); i >= 0 {
		return strings.TrimSpace(s[i+len(thinkEnd):]), true
	}
	return strings.TrimSpace(s), false
}

// stripFence drops a Markdown code fence around the content, as a model not
// held to a schema often writes JSON.
func stripFence(s string) string {
	if !strings.HasPrefix(s, "```") {
		return s
	}
	_, rest, ok := strings.Cut(s, "\n")
	if !ok {
		return s
	}
	body := strings.TrimSpace(rest)
	return strings.TrimSpace(strings.TrimSuffix(body, "```"))
}

// snippet returns the start of a server's error answer for a message.
func snippet(data []byte) string {
	const n = 300
	s := strings.TrimSpace(string(data))
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
