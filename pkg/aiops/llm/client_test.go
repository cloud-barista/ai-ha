package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/aiops/config"
)

// fakeServer answers /v1/chat/completions with the given message and keeps
// the last request it was sent.
type fakeServer struct {
	*httptest.Server
	body   map[string]any
	header http.Header
}

func newFakeServer(t *testing.T, message map[string]any) *fakeServer {
	t.Helper()
	f := &fakeServer{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		f.header = r.Header.Clone()
		switch r.URL.Path {
		case "/v1/chat/completions":
			if err := json.Unmarshal(data, &f.body); err != nil {
				t.Errorf("request body: %v", err)
			}
			writeJSON(t, w, map[string]any{
				"model": "fake-model",
				"choices": []any{map[string]any{
					"message":       message,
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 120, "completion_tokens": 30},
			})
		case "/v1/models":
			writeJSON(t, w, map[string]any{"object": "list", "data": []any{
				map[string]any{"id": "fake-model", "max_model_len": 32768},
				map[string]any{"id": "other"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

// stalledServer never answers. Its handlers return when the test ends, so
// that closing it does not wait on them.
func stalledServer(t *testing.T) *httptest.Server {
	t.Helper()
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	// Cleanups run last first: the handlers are released before Close.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(done) })
	return srv
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("write answer: %v", err)
	}
}

func settings(url string, output config.Output) config.LLM {
	return config.LLM{
		BaseURL:     url + "/v1",
		Model:       "fake-model",
		Output:      output,
		ExtraBody:   map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}},
		Timeout:     5 * time.Second,
		MaxTokens:   256,
		Temperature: 0,
	}
}

func mustClient(t *testing.T, cfg config.LLM) *Client {
	t.Helper()
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return c
}

var request = Request{
	System:     "system prompt",
	User:       "user prompt",
	SchemaName: "answer",
	Schema:     map[string]any{"type": "object"},
}

// Each output mode asks for structured output its own way, and the extra
// body reaches the server beside the agent's own fields.
func TestCompleteSendsEachOutputMode(t *testing.T) {
	for _, tc := range []struct {
		output config.Output
		format string // response_format.type, empty for none
	}{
		{config.OutputJSONSchema, "json_schema"},
		{config.OutputJSONObject, "json_object"},
		{config.OutputNone, ""},
	} {
		t.Run(string(tc.output), func(t *testing.T) {
			srv := newFakeServer(t, map[string]any{"content": `{"cause":"overload"}`})
			reply, err := mustClient(t, settings(srv.URL, tc.output)).Complete(context.Background(), request)
			if err != nil {
				t.Fatalf("complete: %v", err)
			}
			if reply.Content != `{"cause":"overload"}` || reply.Thought || reply.FinishReason != "stop" ||
				reply.PromptTokens != 120 || reply.CompletionTokens != 30 {
				t.Errorf("reply = %+v", reply)
			}

			b := srv.body
			if b["model"] != "fake-model" || b["max_tokens"] != float64(256) || b["temperature"] != float64(0) || b["stream"] != false {
				t.Errorf("request = %v", b)
			}
			msgs, _ := b["messages"].([]any)
			if len(msgs) != 2 {
				t.Fatalf("messages = %v", b["messages"])
			}
			if m, _ := msgs[1].(map[string]any); m["role"] != "user" || m["content"] != "user prompt" {
				t.Errorf("user message = %v", msgs[1])
			}
			if kw, _ := b["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != false {
				t.Errorf("extra body not merged: %v", b)
			}

			rf, has := b["response_format"].(map[string]any)
			if tc.format == "" {
				if has {
					t.Errorf("response_format = %v, want none", rf)
				}
				return
			}
			if rf["type"] != tc.format {
				t.Errorf("response_format = %v", rf)
			}
			if tc.output == config.OutputJSONSchema {
				js, _ := rf["json_schema"].(map[string]any)
				if js["name"] != "answer" || js["strict"] != true || js["schema"] == nil {
					t.Errorf("json_schema = %v", js)
				}
			}
		})
	}
}

// Thinking is discarded whether the server returns it apart or inline, and a
// code fence is removed unless the server held the answer to a schema.
func TestCompleteStripsThinkingAndFences(t *testing.T) {
	for _, tc := range []struct {
		name    string
		output  config.Output
		message map[string]any
		want    string
	}{
		{"reasoning field", config.OutputJSONSchema,
			map[string]any{"content": `{"a":1}`, "reasoning": "let me think"}, `{"a":1}`},
		{"reasoning_content field", config.OutputJSONSchema,
			map[string]any{"content": `{"a":1}`, "reasoning_content": "let me think"}, `{"a":1}`},
		{"think block", config.OutputNone,
			map[string]any{"content": "<think>\nlet me think\n</think>\n\n{\"a\":1}"}, `{"a":1}`},
		{"closing tag only", config.OutputNone,
			map[string]any{"content": "let me think\n</think>{\"a\":1}"}, `{"a":1}`},
		{"fence after thinking", config.OutputJSONObject,
			map[string]any{"content": "<think>hm</think>\n```json\n{\"a\":1}\n```"}, `{"a":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeServer(t, tc.message)
			reply, err := mustClient(t, settings(srv.URL, tc.output)).Complete(context.Background(), request)
			if err != nil {
				t.Fatalf("complete: %v", err)
			}
			if reply.Content != tc.want || !reply.Thought {
				t.Errorf("reply = %+v, want content %q and Thought", reply, tc.want)
			}
		})
	}

	// A schema-held answer is passed on as it is.
	srv := newFakeServer(t, map[string]any{"content": "```json\n{\"a\":1}\n```"})
	reply, err := mustClient(t, settings(srv.URL, config.OutputJSONSchema)).Complete(context.Background(), request)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if reply.Content != "```json\n{\"a\":1}\n```" {
		t.Errorf("content = %q, want it untouched", reply.Content)
	}
}

func TestCompleteSendsTheAPIKey(t *testing.T) {
	srv := newFakeServer(t, map[string]any{"content": "{}"})
	cfg := settings(srv.URL, config.OutputJSONSchema)
	cfg.APIKeyFile = filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(cfg.APIKeyFile, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatalf("seed key: %v", err)
	}
	if _, err := mustClient(t, cfg).Complete(context.Background(), request); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got := srv.header.Get("Authorization"); got != "Bearer s3cret" {
		t.Errorf("Authorization = %q", got)
	}

	// Without a key file there is no header.
	if _, err := mustClient(t, settings(srv.URL, config.OutputJSONSchema)).Complete(context.Background(), request); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got := srv.header.Get("Authorization"); got != "" {
		t.Errorf("Authorization = %q, want none", got)
	}

	if err := os.WriteFile(cfg.APIKeyFile, []byte("\n"), 0o600); err != nil {
		t.Fatalf("seed key: %v", err)
	}
	if _, err := New(cfg); err == nil {
		t.Error("accepted an empty key file")
	}
}

// Past the timeout the call fails with an error that says so, for the
// diagnosis to record as a timeout rather than a failure.
func TestCompleteTimesOut(t *testing.T) {
	srv := stalledServer(t)
	cfg := settings(srv.URL, config.OutputJSONSchema)
	cfg.Timeout = 100 * time.Millisecond

	start := time.Now()
	_, err := mustClient(t, cfg).Complete(context.Background(), request)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a deadline", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %s to give up", took)
	}
}

func TestCompleteReportsRefusals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"response_format is not supported"}`, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	_, err := mustClient(t, settings(srv.URL, config.OutputJSONSchema)).Complete(context.Background(), request)
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusBadRequest || se.Path != "/chat/completions" {
		t.Fatalf("err = %v, want a 400 StatusError", err)
	}

	// A server that answers 200 with something else is not taken for one
	// that answered.
	odd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "<html>proxy login</html>")
	}))
	t.Cleanup(odd.Close)
	if _, err := mustClient(t, settings(odd.URL, config.OutputJSONSchema)).Complete(context.Background(), request); err == nil {
		t.Error("accepted an answer that is not JSON")
	}
}

func TestModels(t *testing.T) {
	srv := newFakeServer(t, nil)
	models, err := mustClient(t, settings(srv.URL, config.OutputJSONSchema)).Models(context.Background())
	if err != nil {
		t.Fatalf("models: %v", err)
	}
	if len(models) != 2 || models[0] != (Model{ID: "fake-model", MaxModelLen: 32768}) || models[1].ID != "other" {
		t.Errorf("models = %+v", models)
	}
}

func TestNewNeedsAServer(t *testing.T) {
	if _, err := New(config.LLM{}); err == nil {
		t.Error("made a client with no server")
	}
}

func TestLocal(t *testing.T) {
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{"http://127.0.0.1:8000/v1", true},
		{"http://[::1]:8000/v1", true},
		{"http://10.1.2.3:8000/v1", true},
		{"http://192.168.0.10:8000/v1", true},
		{"http://172.20.0.5/v1", true},
		{"http://8.8.8.8/v1", false},
		{"https://[2001:4860:4860::8888]/v1", false},
		{"http://localhost:8000/v1", true},
	} {
		c := mustClient(t, config.LLM{BaseURL: tc.url, Model: "m", Timeout: 5 * time.Second})
		got, err := c.Local(context.Background())
		if err != nil {
			t.Errorf("%s: %v", tc.url, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: local = %v, want %v", tc.url, got, tc.want)
		}
	}
}
