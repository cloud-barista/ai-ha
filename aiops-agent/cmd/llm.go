package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/aiops/config"
	"github.com/cloud-barista/ai-ha/pkg/aiops/diag"
	"github.com/cloud-barista/ai-ha/pkg/aiops/llm"
	"github.com/spf13/cobra"
)

var llmCmd = &cobra.Command{
	Use:   "llm",
	Short: "Work with the LLM server the AI inference layer calls",
}

var llmCheckCmd = &cobra.Command{
	Use:   "check",
	Short: "Check that the configured LLM server serves the model and answers as asked",
	Long: `Check the LLM server configured by AIOPS_LLM_* (or the --llm-* flags) before
diagnosing with it: whether its address is in your network, whether it lists
AIOPS_LLM_MODEL, and how one small call asked for structured output in
AIOPS_LLM_OUTPUT's way comes back. The report says what to change when the
answer is refused, thinks first or is not in shape.

The check sends one short question with no diagnosis data in it.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := llm.New(cfg.LLM)
		if err != nil {
			return err
		}
		return checkLLM(cmd.Context(), cmd.OutOrStdout(), c, cfg.LLM)
	},
}

// probeCauses are the choices the check's question offers.
var probeCauses = []string{
	string(diag.CauseModelLoadFailed), string(diag.CauseDeviceMemoryExhausted), string(diag.CauseOverload),
}

// probeRequest is the check's question: small, and shaped like the
// diagnosis, so that it shows how the server treats a schema.
var probeRequest = llm.Request{
	System: "Answer with one JSON object and nothing else.",
	User: "An AI inference API answers HTTP 503. Its GPU memory is 98% used and the service has run for " +
		`three days without restarting. Which cause is most likely? Answer {"cause": "<one of ` +
		strings.Join(probeCauses, ", ") + `>"}.`,
	SchemaName: "probe",
	Schema: map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"cause": map[string]any{"type": "string", "enum": probeCauses}},
		"required":             []string{"cause"},
		"additionalProperties": false,
	},
}

// checkLLM reports on the server, failing when it cannot be diagnosed with.
func checkLLM(ctx context.Context, w io.Writer, c *llm.Client, l config.LLM) error {
	fmt.Fprintln(w, "━━ LLM 서버 확인")
	line(w, "주소", l.BaseURL+" — "+whereText(ctx, c))

	models, err := c.Models(ctx)
	if err != nil {
		line(w, "모델 목록", "가져오지 못함: "+err.Error())
		return fmt.Errorf("failed to list the server's models: %w", err)
	}
	lines(w, "모델 목록", models, func(m llm.Model) string {
		if m.MaxModelLen > 0 {
			return fmt.Sprintf("%s (max_model_len %d)", m.ID, m.MaxModelLen)
		}
		return m.ID
	})
	var problems []string
	if slices.ContainsFunc(models, func(m llm.Model) bool { return m.ID == c.Model() }) {
		line(w, "설정 모델", c.Model()+" — 목록에 있음")
	} else {
		line(w, "설정 모델", c.Model()+" — 목록에 없음: AIOPS_LLM_MODEL을 목록의 ID로")
		problems = append(problems, "the model is not listed")
	}
	line(w, "출력 방식", string(l.Output))

	start := time.Now()
	reply, err := c.Complete(ctx, probeRequest)
	took := time.Since(start).Round(time.Millisecond)
	if err != nil {
		line(w, "시험 호출", fmt.Sprintf("실패 (%s): %s", took, err))
		if hint := callHint(err, l); hint != "" {
			line(w, "", hint)
		}
		return fmt.Errorf("the test call failed: %w", err)
	}
	line(w, "시험 호출", fmt.Sprintf("%s · 토큰 입력 %d / 출력 %d · 종료 사유 %s",
		took, reply.PromptTokens, reply.CompletionTokens, reply.FinishReason))
	if reply.Thought {
		line(w, "생각 부분", "있음 — 시간과 토큰을 씀. 엔진·모델이 지원하면 AIOPS_LLM_EXTRA_BODY로 끄기")
	} else {
		line(w, "생각 부분", "없음")
	}
	if err := checkProbe(reply.Content); err != nil {
		line(w, "답", fmt.Sprintf("%s — 형식 틀림: %s", reply.Content, err))
		if l.Output != config.OutputJSONSchema {
			line(w, "", "AIOPS_LLM_OUTPUT=json_schema를 받는 서버면 그쪽이 형식을 지킴")
		}
		problems = append(problems, "the answer is not in shape")
	} else {
		line(w, "답", reply.Content+" — 형식 맞음")
	}

	if len(problems) > 0 {
		return fmt.Errorf("the LLM server check found problems: %s", strings.Join(problems, ", "))
	}
	return nil
}

// whereText says whether the diagnosis context stays in the network.
func whereText(ctx context.Context, c *llm.Client) string {
	local, err := c.Local(ctx)
	switch {
	case err != nil:
		return "네트워크 안인지 확인 못 함: " + err.Error()
	case local:
		return "사설망 · 루프백"
	default:
		return "외부 주소: 진단 컨텍스트가 네트워크 밖으로 나감"
	}
}

// callHint suggests what to change after a failed call.
func callHint(err error, l config.LLM) string {
	var se *llm.StatusError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "AIOPS_LLM_TIMEOUT 안에 답하지 않음: 서버 부하나 생각 부분을 확인"
	case errors.As(err, &se) && se.Code == http.StatusBadRequest && l.Output != config.OutputNone:
		return "서버가 요청을 거부함: response_format을 받지 않으면 AIOPS_LLM_OUTPUT=json_object 또는 none"
	default:
		return ""
	}
}

// checkProbe checks the answer to the probe: one object naming one of the
// offered causes.
func checkProbe(content string) error {
	dec := json.NewDecoder(strings.NewReader(content))
	dec.DisallowUnknownFields()
	var ans struct {
		Cause string `json:"cause"`
	}
	if err := dec.Decode(&ans); err != nil {
		return fmt.Errorf("JSON 해석 실패: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("JSON 객체 뒤에 다른 내용이 있음")
	}
	if !slices.Contains(probeCauses, ans.Cause) {
		return fmt.Errorf("cause %q가 선택지 밖", ans.Cause)
	}
	return nil
}

func init() {
	llmCmd.AddCommand(llmCheckCmd)
	rootCmd.AddCommand(llmCmd)
}
