package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cloud-barista/ai-ha/pkg/aiops/diag"
)

// fakeLLM is an OpenAI-compatible server that serves fake-model and answers
// every chat completion with the same content.
type fakeLLM struct {
	*httptest.Server
	calls atomic.Int32
}

func newFakeLLM(t *testing.T, content string) *fakeLLM {
	t.Helper()
	f := &fakeLLM{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		var answer any
		switch r.URL.Path {
		case "/v1/models":
			answer = map[string]any{"object": "list", "data": []any{map[string]any{"id": "fake-model", "max_model_len": 32768}}}
		case "/v1/chat/completions":
			f.calls.Add(1)
			answer = map[string]any{
				"choices": []any{map[string]any{
					"message":       map[string]any{"content": content},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 1500, "completion_tokens": 140},
			}
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(answer); err != nil {
			t.Errorf("write answer: %v", err)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeLLM) base() string { return f.URL + "/v1" }

// s4Answer answers S4 as a model following the prompt would, citing S4's
// evidence with the given value for the health code.
func s4Answer(t *testing.T, healthCode string) string {
	t.Helper()
	return s4AnswerSaying(t, healthCode,
		"GPU 메모리 사용률이 98%이고 헬스 API가 503을 반환한다. 장치 메모리 부족이 가장 유력하므로 GPU 메모리를 먼저 확인한다.")
}

// warnedSummary has what the prompt asks a summary to leave out, as a 9B
// model served by vLLM wrote it: a Japanese spelling, and a failover
// suggested for a fault type that does not allow one.
const warnedSummary = "GPU 메모리가 98%로 거의 찼고 서비스는稼動 중이다. 필요시 standby 로 트래픽을 전환하세요."

// s4AnswerSaying is s4Answer with the given summary.
func s4AnswerSaying(t *testing.T, healthCode, summary string) string {
	t.Helper()
	ref := func(id, value string) map[string]any { return map[string]any{"id": id, "value": value} }
	data, err := json.Marshal(map[string]any{
		"faultType": "api_degraded",
		"causes": []any{
			map[string]any{"cause": "device_memory_exhausted", "confidence": 0.7,
				"evidence": []any{ref("primary.gpu.memory_used_pct", "98"), ref("primary.health.code", healthCode)}},
			map[string]any{"cause": "overload", "confidence": 0.2,
				"evidence": []any{ref("primary.health.code", healthCode)}},
			map[string]any{"cause": "model_load_failed", "confidence": 0.1,
				"evidence": []any{ref("primary.service.uptime_s", "259200")}},
		},
		"action":  "investigate",
		"summary": summary,
	})
	if err != nil {
		t.Fatalf("encode answer: %v", err)
	}
	return string(data)
}

func allScenarios() []string {
	var paths []string
	for _, f := range scenarioFiles {
		paths = append(paths, scenarioPath(f))
	}
	return paths
}

// With a server, S4 is confirmed by AI inference and S1 to S3 are not sent:
// the rule and correlation layers confirm them first.
func TestScenariosWithLLM(t *testing.T) {
	llm := newFakeLLM(t, s4Answer(t, "503"))
	args := append([]string{"diagnose", "--format", "json", "--out", t.TempDir(),
		"--llm-base-url", llm.base(), "--llm-model", "fake-model"}, allScenarios()...)
	stdout, err := run(t, args...)
	if err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	recs := parseRecords(t, stdout)
	if len(recs) != 4 {
		t.Fatalf("%d records", len(recs))
	}
	if n := llm.calls.Load(); n != 1 {
		t.Errorf("%d calls to the model, want 1 for S4", n)
	}
	for _, r := range recs[:3] {
		if d := r.Diagnosis; d.LLMCalls != 0 || d.Layer == diag.LayerAI || d.Inference != nil {
			t.Errorf("%s: diagnosis = %+v", r.Scenario, *d)
		}
	}

	d := recs[3].Diagnosis
	if d.Layer != diag.LayerAI || d.FaultType != diag.FaultAPIDegraded || d.Severity != diag.SeverityWarning ||
		d.Action != diag.ActionInvestigate || d.LLMCalls != 1 || d.AIIncomplete != "" || len(d.Causes) != 3 ||
		d.Causes[0].Cause != diag.CauseDeviceMemoryExhausted || d.SummaryWarnings != nil {
		t.Fatalf("S4: diagnosis = %+v", *d)
	}
	if d.Inference == nil || d.Inference.Model != "fake-model" || d.Inference.PromptTokens != 1500 {
		t.Errorf("S4: inference = %+v", d.Inference)
	}
}

func TestTextReportWithLLM(t *testing.T) {
	llm := newFakeLLM(t, s4AnswerSaying(t, "503", warnedSummary))
	out, err := run(t, "diagnose", "--out", t.TempDir(), "--llm-base-url", llm.base(), "--llm-model", "fake-model",
		scenarioPath("s4-api-degraded.json"))
	if err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	if strings.Contains(out, "━━ 요약") {
		t.Errorf("a summary after one scenario:\n%s", out)
	}
	for _, want := range []string{
		"AI 추론 · LLM 1회", "API 오류 · 지연", "심각도     경고\n",
		"원인 후보  1. 장치 메모리 부족 (0.70) — primary.gpu.memory_used_pct = 98 (프로토타입 입력), primary.health.code = 503",
		"           2. 과부하 (0.20)", "설명       " + warnedSummary + "\n",
		"요약 경고  한자·가나 섞임: 稼動\n",
		`           범위 밖 조치(failover)를 권하는 문장: "필요시 standby 로 트래픽을 전환하세요."` + "\n",
		"권고 조치  운영자 조사", "검증       구조 통과 · 원인 범위 통과 · 근거 통과",
		"추론       fake-model · 입력 sha256:", "토큰 입력 1500 / 출력 140",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
}

// The demo's summary: S4 confirmed by AI inference, the only LLM call.
func TestSummaryWithLLM(t *testing.T) {
	llm := newFakeLLM(t, s4Answer(t, "503"))
	args := append([]string{"diagnose", "--out", t.TempDir(), "--llm-base-url", llm.base(), "--llm-model", "fake-model"},
		allScenarios()...)
	out, err := run(t, args...)
	if err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	_, summary, ok := strings.Cut(out, "━━ 요약 · 4건\n")
	if !ok {
		t.Fatalf("no summary:\n%s", out)
	}
	for _, want := range []string{
		"S2 운영 노드 정지  상관 판정 · LLM 0회 · ", " · 긴급 · 대기 환경 전환 — 운영자 승인 필요\n",
		"S4 API 오류·지연   AI 추론 · LLM 1회 · ",
		" · 경고 · 운영자 조사 · 원인 후보 3개, 1순위 장치 메모리 부족 (0.70) · 근거 검증 통과\n",
		"규칙 판정 1건 · 상관 판정 2건 · AI 추론 1건 · LLM 1회 ",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, summary)
		}
	}
}

// --html writes the run as one page: the layers' counts, the summary table
// and each incident, with the model's words escaped.
func TestHTMLReport(t *testing.T) {
	answer := s4AnswerSaying(t, "503", "<script>alert(1)</script> "+warnedSummary)
	llm := newFakeLLM(t, answer)
	dir := t.TempDir()
	page := filepath.Join(dir, "html", "report.html")
	args := append([]string{"diagnose", "--format", "json", "--out", dir, "--html", page,
		"--llm-base-url", llm.base(), "--llm-model", "fake-model"}, allScenarios()...)
	if _, err := run(t, args...); err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	html := readFile(t, page)
	for _, want := range []string{
		"<!doctype html>", "<title>HA 지원 에이전트 진단</title>", "<dt>AI 추론 모델</dt><dd>fake-model</dd>",
		`<span class="badge layer-rule">규칙 판정</span>`, `<span class="badge layer-ai">AI 추론</span>`,
		`<span class="badge sev-warning">경고</span>`, "운영자 조사 · 1순위 장치 메모리 부족 (0.70) · 요약 경고 2건",
		`<li><span class="chip warn">요약 경고</span><span>한자·가나 섞임: 稼動</span></li>`,
		"범위 밖 조치(failover)를 권하는 문장: &#34;필요시 standby 로 트래픽을 전환하세요.&#34;",
		"aiha-framework ha failover inference-ha --incident inc-", `<span class="chip unverifiable">확인 불가</span>`,
		`<span class="chip passed">근거 통과</span>`, `style="width: 70%"`,
		"&lt;script&gt;alert(1)&lt;/script&gt; GPU 메모리가 98%로",
		"규칙 판정 1건 · 상관 판정 2건 · AI 추론 1건 · LLM 1회",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(html, "<script>") || strings.Contains(html, "http://") || strings.Contains(html, "https://") {
		t.Error("page has a script or fetches something")
	}

	// Without a model the page says so, and S4 stays unconfirmed.
	page = filepath.Join(dir, "off.html")
	if _, err := run(t, append([]string{"diagnose", "--out", dir, "--html", page}, allScenarios()...)...); err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	html = readFile(t, page)
	for _, want := range []string{"<dt>AI 추론 모델</dt><dd>꺼짐</dd>", `<span class="badge layer-none">미확정</span>`,
		"미완료 (꺼짐)", "미확정 1건"} {
		if !strings.Contains(html, want) {
			t.Errorf("page without a model lacks %q", want)
		}
	}
}

// An answer whose evidence does not match the input is rejected: S4 stays
// unconfirmed at the framework verdict's severity.
func TestRejectedAnswer(t *testing.T) {
	llm := newFakeLLM(t, s4Answer(t, "500"))
	out, err := run(t, "diagnose", "--out", t.TempDir(), "--llm-base-url", llm.base(), "--llm-model", "fake-model",
		scenarioPath("s4-api-degraded.json"))
	if err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	for _, want := range []string{
		"미확정 · LLM 1회", "경고 (미확정: 프레임워크 판정 error 기준)",
		`AI 추론    미완료 (결과 기각): 근거 불일치: primary.health.code 인용값 "500", 입력값 "503"`,
		"검증       구조 통과 · 원인 범위 통과 · 근거 실패",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
}

// A server that is down or too slow leaves S4 unconfirmed, and the run still
// succeeds.
func TestLLMUnavailable(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	downURL := down.URL + "/v1"
	down.Close()

	done := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	t.Cleanup(stalled.Close)
	t.Cleanup(func() { close(done) })

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"down", []string{"--llm-base-url", downURL}, diag.AIError},
		{"too slow", []string{"--llm-base-url", stalled.URL + "/v1", "--llm-timeout", "200ms"}, diag.AITimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"diagnose", "--format", "json", "--out", t.TempDir(), "--llm-model", "fake-model"}, tc.args...)
			stdout, err := run(t, append(args, scenarioPath("s4-api-degraded.json"))...)
			if err != nil {
				t.Fatalf("diagnose: %v", err)
			}
			d := parseRecords(t, stdout)[0].Diagnosis
			if d.Layer != "" || d.AIIncomplete != tc.want || d.Severity != diag.SeverityWarning || d.LLMCalls != 1 ||
				d.Inference == nil || d.Inference.Error == "" {
				t.Errorf("diagnosis = %+v", *d)
			}
		})
	}
}

// --no-llm leaves a configured server alone for the run.
func TestNoLLM(t *testing.T) {
	llm := newFakeLLM(t, s4Answer(t, "503"))
	stdout, err := run(t, "diagnose", "--format", "json", "--out", t.TempDir(), "--no-llm",
		"--llm-base-url", llm.base(), "--llm-model", "fake-model", scenarioPath("s4-api-degraded.json"))
	if err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	if d := parseRecords(t, stdout)[0].Diagnosis; d.AIIncomplete != diag.AIDisabled || llm.calls.Load() != 0 {
		t.Errorf("diagnosis = %+v, %d calls", *d, llm.calls.Load())
	}
}

func TestLLMCheck(t *testing.T) {
	t.Run("ready", func(t *testing.T) {
		llm := newFakeLLM(t, `{"cause":"device_memory_exhausted"}`)
		out, err := run(t, "llm", "check", "--llm-base-url", llm.base(), "--llm-model", "fake-model")
		if err != nil {
			t.Fatalf("check: %v\n%s", err, out)
		}
		for _, want := range []string{"사설망 · 루프백", "fake-model (max_model_len 32768)", "fake-model — 목록에 있음",
			"출력 방식  json_schema", "생각 부분  없음", "형식 맞음"} {
			if !strings.Contains(out, want) {
				t.Errorf("report lacks %q:\n%s", want, out)
			}
		}
	})
	t.Run("thinking", func(t *testing.T) {
		llm := newFakeLLM(t, "<think>hm</think>\n```json\n{\"cause\":\"overload\"}\n```")
		out, err := run(t, "llm", "check", "--llm-base-url", llm.base(), "--llm-model", "fake-model", "--llm-output", "none")
		if err != nil {
			t.Fatalf("check: %v\n%s", err, out)
		}
		if !strings.Contains(out, "생각 부분  있음") || !strings.Contains(out, "형식 맞음") {
			t.Errorf("report:\n%s", out)
		}
	})
	t.Run("model not listed", func(t *testing.T) {
		llm := newFakeLLM(t, `{"cause":"overload"}`)
		out, err := run(t, "llm", "check", "--llm-base-url", llm.base(), "--llm-model", "other-model")
		if err == nil || !strings.Contains(out, "목록에 없음") {
			t.Errorf("err = %v, report:\n%s", err, out)
		}
	})
	t.Run("answer out of shape", func(t *testing.T) {
		llm := newFakeLLM(t, `{"cause":"cosmic rays"}`)
		out, err := run(t, "llm", "check", "--llm-base-url", llm.base(), "--llm-model", "fake-model", "--llm-output", "json_object")
		if err == nil || !strings.Contains(out, "형식 틀림") || !strings.Contains(out, "AIOPS_LLM_OUTPUT=json_schema") {
			t.Errorf("err = %v, report:\n%s", err, out)
		}
	})
	t.Run("response_format refused", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				_, _ = io.WriteString(w, `{"data":[{"id":"fake-model"}]}`)
				return
			}
			http.Error(w, `{"error":"unknown field response_format"}`, http.StatusBadRequest)
		}))
		t.Cleanup(srv.Close)
		out, err := run(t, "llm", "check", "--llm-base-url", srv.URL+"/v1", "--llm-model", "fake-model")
		if err == nil || !strings.Contains(out, "AIOPS_LLM_OUTPUT=json_object 또는 none") {
			t.Errorf("err = %v, report:\n%s", err, out)
		}
	})
	t.Run("no server", func(t *testing.T) {
		if _, err := run(t, "llm", "check"); err == nil {
			t.Error("checked with no server configured")
		}
	})
}
