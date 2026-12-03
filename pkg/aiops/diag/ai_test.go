package diag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/aiops/llm"
)

// fakeModel answers with a fixed reply or error and keeps what it was asked.
type fakeModel struct {
	reply *llm.Reply
	err   error
	req   llm.Request
	calls int
}

func (f *fakeModel) Complete(_ context.Context, req llm.Request) (*llm.Reply, error) {
	f.calls++
	f.req = req
	return f.reply, f.err
}

func (f *fakeModel) Model() string { return "fake-model" }

// answering returns a model that gives the answer as its content.
func answering(t *testing.T, ans map[string]any) *fakeModel {
	t.Helper()
	data, err := json.Marshal(ans)
	if err != nil {
		t.Fatalf("encode answer: %v", err)
	}
	return &fakeModel{reply: &llm.Reply{Content: string(data), FinishReason: "stop", PromptTokens: 900, CompletionTokens: 120}}
}

// apiDegraded is S4 in short: the primary's health API answers 503 while
// its GPU memory is nearly full.
func apiDegraded() *Scenario {
	sc := scenario("error", healthFailed)
	sc.Group.Primary.HealthCode = 503
	sc.Observations = []Observation{{ID: "primary.gpu.memory_used_pct", Value: "98", CollectedAt: at.Add(-5 * time.Second)}}
	return sc
}

// validAnswer is an answer that passes every check, its causes not yet in
// order.
func validAnswer() map[string]any {
	return map[string]any{
		"faultType": "api_degraded",
		"causes": []any{
			map[string]any{"cause": "overload", "confidence": 0.2,
				"evidence": []any{map[string]any{"id": "primary.health.code", "value": "503"}}},
			map[string]any{"cause": "device_memory_exhausted", "confidence": 0.7,
				"evidence": []any{
					map[string]any{"id": "primary.gpu.memory_used_pct", "value": "98"},
					map[string]any{"id": "primary.health.code", "value": "503"},
				}},
			map[string]any{"cause": "model_load_failed", "confidence": 0.1,
				"evidence": []any{map[string]any{"id": "primary.service", "value": "active"}}},
		},
		"action":  "investigate",
		"summary": "GPU 메모리가 98%로 거의 찼고 헬스 API가 503을 반환한다. 장치 메모리 부족이 가장 유력하다.",
	}
}

func causeAt(ans map[string]any, i int) map[string]any {
	return ans["causes"].([]any)[i].(map[string]any)
}

func diagnoseWith(t *testing.T, sc *Scenario, m Completer) Diagnosis {
	t.Helper()
	d, err := Diagnose(context.Background(), mustContext(t, sc), m)
	if err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	return d
}

func TestAIConfirms(t *testing.T) {
	m := answering(t, validAnswer())
	d := diagnoseWith(t, apiDegraded(), m)

	if d.Layer != LayerAI || d.FaultType != FaultAPIDegraded || d.Severity != SeverityWarning ||
		d.Action != ActionInvestigate || d.ApprovalRequired || d.AIIncomplete != "" || d.Undetermined != "" ||
		d.LLMCalls != 1 || d.Summary == "" || d.SummaryWarnings != nil {
		t.Fatalf("diagnosis = %+v", d)
	}
	if len(d.Causes) != 3 || d.Causes[0].Cause != CauseDeviceMemoryExhausted || d.Causes[1].Cause != CauseOverload ||
		d.Causes[2].Cause != CauseModelLoadFailed {
		t.Errorf("causes = %+v, want the most likely first", d.Causes)
	}
	if v := d.Validation; v == nil || v.Schema != CheckPassed || v.Scope != CheckPassed || v.Evidence != CheckPassed {
		t.Errorf("validation = %+v", d.Validation)
	}
	inf := d.Inference
	if inf == nil || inf.Model != "fake-model" || !strings.HasPrefix(inf.InputHash, "sha256:") ||
		inf.PromptTokens != 900 || inf.CompletionTokens != 120 || inf.Error != "" {
		t.Errorf("inference = %+v", inf)
	}

	// The same incident gives the same input.
	again := diagnoseWith(t, apiDegraded(), answering(t, validAnswer()))
	if again.Inference.InputHash != inf.InputHash {
		t.Errorf("input hash %s, then %s", inf.InputHash, again.Inference.InputHash)
	}
}

// A fault the AI inference layer confirms is as severe as its type, but no
// less severe than the framework's verdict: a failing health API stays a
// warning, a slow one is a caution.
func TestAISeverity(t *testing.T) {
	slow := apiDegraded()
	slow.Group.Verdict = "attention"
	slow.Group.Reasons = []Reason{{Code: "primary_health_slow", Severity: "attention", Node: "primary"}}
	for name, tc := range map[string]struct {
		sc   *Scenario
		want Severity
	}{
		"health failed": {apiDegraded(), SeverityWarning},
		"health slow":   {slow, SeverityCaution},
	} {
		d := diagnoseWith(t, tc.sc, answering(t, validAnswer()))
		if d.Layer != LayerAI || d.FaultType != FaultAPIDegraded || d.Severity != tc.want {
			t.Errorf("%s: layer %s, fault %s, severity %s, want %s", name, d.Layer, d.FaultType, d.Severity, tc.want)
		}
	}
	if got := moreSevere(SeverityCaution, SeverityCritical); got != SeverityCritical {
		t.Errorf("moreSevere(caution, critical) = %s", got)
	}
}

// A summary with what the prompt asks it to leave out is warned about, not
// rejected: the answer still confirms the fault.
func TestAISummaryWarnings(t *testing.T) {
	ans := validAnswer()
	ans["summary"] = realSummary
	d := diagnoseWith(t, apiDegraded(), answering(t, ans))
	if d.Layer != LayerAI || d.Summary != realSummary {
		t.Fatalf("diagnosis = %+v", d)
	}
	if len(d.SummaryWarnings) != 2 || !strings.Contains(d.SummaryWarnings[0], "稼動") ||
		!strings.Contains(d.SummaryWarnings[1], "failover") {
		t.Errorf("summary warnings = %q", d.SummaryWarnings)
	}
}

// A citation is read for its id and value only: a model not held to a schema
// copies the evidence item's other fields too, and that does not reject it.
// Anywhere else an unknown field still does (TestAIRejects).
func TestAICitationExtraFieldsAreIgnored(t *testing.T) {
	ans := validAnswer()
	causeAt(ans, 0)["evidence"] = []any{map[string]any{
		"id": "primary.health.code", "value": "503", "source": "report", "collectedAt": "2026-12-02T02:59:50Z",
	}}
	d := diagnoseWith(t, apiDegraded(), answering(t, ans))
	if d.Layer != LayerAI || d.Validation.Evidence != CheckPassed {
		t.Fatalf("diagnosis = %+v", d)
	}
	want := []EvidenceRef{{ID: "primary.health.code", Value: "503"}}
	for _, cf := range d.Causes {
		if cf.Cause == CauseOverload && !slices.Equal(cf.Evidence, want) {
			t.Errorf("overload evidence = %+v, want %+v", cf.Evidence, want)
		}
	}

	// The value is still compared.
	causeAt(ans, 0)["evidence"] = []any{map[string]any{"id": "primary.health.code", "value": "500", "source": "report"}}
	checkRejected(t, diagnoseWith(t, apiDegraded(), answering(t, ans)), "evidence", "인용값")
}

// The model is given the incident's scope only, and nothing that addresses a
// machine.
func TestAIInput(t *testing.T) {
	m := answering(t, validAnswer())
	diagnoseWith(t, apiDegraded(), m)

	if m.req.System != systemPrompt || m.req.SchemaName == "" {
		t.Errorf("request = %+v", m.req)
	}
	var in struct {
		Evidence []Evidence   `json:"evidence"`
		Findings ruleFindings `json:"ruleFindings"`
		Scope    []struct {
			FaultType FaultType `json:"faultType"`
		} `json:"scope"`
	}
	if err := json.Unmarshal([]byte(m.req.User), &in); err != nil {
		t.Fatalf("user message: %v", err)
	}
	if len(in.Scope) != 1 || in.Scope[0].FaultType != FaultAPIDegraded {
		t.Errorf("scope = %+v", in.Scope)
	}
	if in.Findings.Undetermined == "" || len(in.Evidence) == 0 {
		t.Errorf("findings = %+v, %d evidence items", in.Findings, len(in.Evidence))
	}
	for _, s := range []string{"10.0.1.20", "/dev/disk", "sys-primary", "sys-standby"} {
		if strings.Contains(m.req.User, s) {
			t.Errorf("user message carries %q", s)
		}
	}

	props := m.req.Schema["properties"].(map[string]any)
	if got := props["faultType"].(map[string]any)["enum"]; !slices.Equal(got.([]string), []string{"api_degraded"}) {
		t.Errorf("faultType enum = %v", got)
	}
	if got := props["action"].(map[string]any)["enum"]; !slices.Equal(got.([]string), []string{"observe", "investigate"}) {
		t.Errorf("action enum = %v", got)
	}
	if c := props["causes"].(map[string]any); c["minItems"] != 3 || c["maxItems"] != 3 {
		t.Errorf("causes = %v, want all three of api_degraded's", c)
	}
}

// An answer that fails a check is rejected: the incident stays unconfirmed at
// its provisional severity, and the record says which check failed.
func TestAIRejects(t *testing.T) {
	cases := []struct {
		name   string
		spoil  func(map[string]any)
		failed string // the check that fails
		detail string
	}{
		{"value differs", func(a map[string]any) {
			causeAt(a, 0)["evidence"] = []any{map[string]any{"id": "primary.health.code", "value": "500"}}
		}, "evidence", "인용값"},
		{"unknown item", func(a map[string]any) {
			causeAt(a, 0)["evidence"] = []any{map[string]any{"id": "primary.gpu.temperature_c", "value": "90"}}
		}, "evidence", "입력에 없음"},
		{"cause of another fault", func(a map[string]any) { causeAt(a, 0)["cause"] = "abnormal_exit" }, "scope", "원인 후보가 아닌"},
		{"fault out of scope", func(a map[string]any) { a["faultType"] = "primary_service_stopped" }, "scope", "장애 유형"},
		{"action out of scope", func(a map[string]any) { a["action"] = "failover" }, "scope", "권고 조치가 아닌"},
		{"cause twice", func(a map[string]any) { causeAt(a, 0)["cause"] = "device_memory_exhausted" }, "scope", "중복"},
		{"cause left out", func(a map[string]any) { a["causes"] = a["causes"].([]any)[:2] }, "scope", "model_load_failed 빠짐"},
		{"unknown field", func(a map[string]any) { a["severity"] = "critical" }, "schema", "JSON"},
		{"no confidence", func(a map[string]any) { delete(causeAt(a, 0), "confidence") }, "schema", "confidence"},
		{"confidence above 1", func(a map[string]any) { causeAt(a, 0)["confidence"] = 1.5 }, "schema", "0~1"},
		{"no evidence", func(a map[string]any) { causeAt(a, 0)["evidence"] = []any{} }, "schema", "evidence"},
		{"no summary", func(a map[string]any) { a["summary"] = " " }, "schema", "summary"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ans := validAnswer()
			tc.spoil(ans)
			checkRejected(t, diagnoseWith(t, apiDegraded(), answering(t, ans)), tc.failed, tc.detail)
		})
	}

	t.Run("not JSON", func(t *testing.T) {
		m := &fakeModel{reply: &llm.Reply{Content: "장치 메모리 부족으로 보입니다.", FinishReason: "stop"}}
		checkRejected(t, diagnoseWith(t, apiDegraded(), m), "schema", "JSON")
	})
	t.Run("text after the object", func(t *testing.T) {
		m := answering(t, validAnswer())
		m.reply.Content += "\n이상입니다."
		checkRejected(t, diagnoseWith(t, apiDegraded(), m), "schema", "뒤에")
	})
	t.Run("cut short", func(t *testing.T) {
		m := answering(t, validAnswer())
		m.reply.Content = m.reply.Content[:40]
		m.reply.FinishReason = "length"
		checkRejected(t, diagnoseWith(t, apiDegraded(), m), "schema", "AIOPS_LLM_MAX_TOKENS")
	})
}

func checkRejected(t *testing.T, d Diagnosis, failed, detail string) {
	t.Helper()
	if d.Layer != "" || d.AIIncomplete != AIRejected || d.Severity != SeverityWarning || d.LLMCalls != 1 ||
		d.Causes != nil || d.Action != "" || d.Undetermined == "" {
		t.Fatalf("diagnosis = %+v", d)
	}
	v := d.Validation
	if v == nil {
		t.Fatal("no validation recorded")
	}
	got := map[string]CheckResult{"schema": v.Schema, "scope": v.Scope, "evidence": v.Evidence}
	if got[failed] != CheckFailed {
		t.Errorf("validation = %+v, want %s failed", *v, failed)
	}
	if !strings.Contains(v.Detail, detail) {
		t.Errorf("detail = %q, want it to mention %q", v.Detail, detail)
	}
}

// A call that fails or runs out of time leaves the incident unconfirmed and
// says which.
func TestAICallFails(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("failed to call /chat/completions: %w", context.DeadlineExceeded), AITimeout},
		{errors.New("failed to call /chat/completions: connection refused"), AIError},
	} {
		d := diagnoseWith(t, apiDegraded(), &fakeModel{err: tc.err})
		if d.Layer != "" || d.AIIncomplete != tc.want || d.Severity != SeverityWarning || d.LLMCalls != 1 ||
			d.Inference == nil || d.Inference.Error == "" || d.Validation != nil {
			t.Errorf("%v: diagnosis = %+v", tc.err, d)
		}
	}
}

// A cancelled run stops rather than recording a failure.
func TestAICancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Diagnose(ctx, mustContext(t, apiDegraded()), &fakeModel{err: context.Canceled})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want cancelled", err)
	}
}

// An incident whose conditions bring no fault type into scope is not sent.
func TestAIOutOfScopeIsNotCalled(t *testing.T) {
	sc := primaryDown()
	sc.Group.Standby.ReportedAt = ago(3 * time.Minute)
	m := answering(t, validAnswer())
	d := diagnoseWith(t, sc, m)
	if d.AIIncomplete != AIOutOfScope || m.calls != 0 || d.LLMCalls != 0 || d.Inference != nil {
		t.Errorf("diagnosis = %+v, %d calls", d, m.calls)
	}
}

// The model's action goes through the same preconditions as any layer's: a
// restart it recommends for a primary that has gone quiet is held back.
func TestAIActionIsHeldByPreconditions(t *testing.T) {
	sc := scenario("error", Reason{Code: "primary_service_down", Severity: "error", Node: "primary"})
	sc.Group.Primary.ReportedAt = ago(3 * time.Minute)
	sc.Group.Primary.ServiceUp = false
	d := diagnoseWith(t, sc, answering(t, map[string]any{
		"faultType": "primary_service_stopped",
		"causes": []any{
			map[string]any{"cause": "abnormal_exit", "confidence": 0.5,
				"evidence": []any{map[string]any{"id": "primary.service", "value": "inactive"}}},
			map[string]any{"cause": "out_of_memory", "confidence": 0.3,
				"evidence": []any{map[string]any{"id": "primary.service", "value": "inactive"}}},
			map[string]any{"cause": "misconfiguration", "confidence": 0.2,
				"evidence": []any{map[string]any{"id": "primary.service", "value": "inactive"}}},
		},
		"action":  "restart_service",
		"summary": "운영 서비스가 정지했다.",
	}))
	if d.Layer != LayerAI || d.Severity != SeverityCritical || d.Action != ActionInvestigate ||
		d.HeldAction != ActionRestartService || d.ApprovalRequired {
		t.Fatalf("diagnosis = %+v", d)
	}
	if got := preconditionStatus(d)[PrePrimaryReportFresh]; got != PreconditionUnmet {
		t.Errorf("%s = %s, want unmet", PrePrimaryReportFresh, got)
	}
}

// Every scope entry can be told apart, and lets the model fall back on
// investigation when the evidence does not settle it.
func TestScopeEntries(t *testing.T) {
	for _, e := range aiScope {
		if len(e.Causes) == 0 || len(e.triggers) == 0 || e.Checks == "" {
			t.Errorf("%s: causes %v, triggers %v, checks %q", e.FaultType, e.Causes, e.triggers, e.Checks)
		}
		if !slices.Contains(e.Actions, ActionInvestigate) {
			t.Errorf("%s: actions %v lack investigate", e.FaultType, e.Actions)
		}
	}
}
