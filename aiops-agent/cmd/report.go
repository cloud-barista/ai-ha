package cmd

import (
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/cloud-barista/ai-ha/pkg/aiops/diag"
)

// The report is in Korean, for the operators who read it; codes stay as they
// are in --format json.

var layerLabels = map[diag.Layer]string{
	diag.LayerRule:        "규칙 판정",
	diag.LayerCorrelation: "상관 판정",
	diag.LayerAI:          "AI 추론",
}

var severityLabels = map[diag.Severity]string{
	diag.SeverityCritical: "긴급",
	diag.SeverityWarning:  "경고",
	diag.SeverityCaution:  "주의",
	diag.SeverityInfo:     "정보",
}

var actionLabels = map[diag.Action]string{
	diag.ActionObserve:           "관찰 유지",
	diag.ActionRestartService:    "서비스 재기동",
	diag.ActionFailover:          "대기 환경 전환",
	diag.ActionRestoreFromBackup: "백업 기반 복구",
	diag.ActionInvestigate:       "운영자 조사",
}

var faultLabels = map[diag.FaultType]string{
	diag.FaultSplitBrain:            "split-brain",
	diag.FaultPrimaryNodeDown:       "운영 노드 무응답 (정지 추정)",
	diag.FaultMgmtLinkLost:          "관리망 단절 또는 에이전트 정지",
	diag.FaultPrimaryServiceStopped: "운영 서비스 정지",
	diag.FaultAPIDegraded:           "API 오류 · 지연",
}

var causeLabels = map[diag.Cause]string{
	diag.CauseModelLoadFailed:       "모델 로딩 실패",
	diag.CauseDeviceMemoryExhausted: "장치 메모리 부족",
	diag.CauseOverload:              "과부하",
	diag.CauseAbnormalExit:          "비정상 종료",
	diag.CauseOutOfMemory:           "메모리 부족",
	diag.CauseMisconfiguration:      "설정 오류",
}

var aiIncompleteLabels = map[string]string{
	diag.AIDisabled:   "꺼짐",
	diag.AIOutOfScope: "원인 범위 밖",
	diag.AITimeout:    "시간 초과",
	diag.AIError:      "호출 실패",
	diag.AIRejected:   "결과 기각",
}

var checkLabels = map[diag.CheckResult]string{
	diag.CheckPassed:  "통과",
	diag.CheckFailed:  "실패",
	diag.CheckSkipped: "건너뜀",
}

var preconditionLabels = map[string]string{
	diag.PreFailoverPending:     "장애 전환 가능 상태",
	diag.PreStandbyReady:        "대기 노드 준비",
	diag.PrePrimaryFenced:       "운영 노드 펜싱",
	diag.PreStandbyDataCurrent:  "대기 데이터 최신",
	diag.PrePrimaryReportFresh:  "운영 노드 보고 최신",
	diag.PreRestartsWithinLimit: "재기동 횟수 이내",
}

var preconditionStatusLabels = map[diag.PreconditionStatus]string{
	diag.PreconditionMet:          "충족",
	diag.PreconditionUnmet:        "불충족",
	diag.PreconditionUnverifiable: "확인 불가",
}

// labelWidth is the display width labels are padded to.
const labelWidth = 11

// writeText writes one scenario's outcome for an operator.
func writeText(w io.Writer, c *diag.Context, rec record, elapsed time.Duration) {
	inc := c.Incident
	fmt.Fprintf(w, "━━ %s · %s\n", rec.Scenario, inc.GroupName)
	d := rec.Diagnosis
	if d == nil {
		line(w, "판정", "이상 없음 — 프레임워크 판정 ok, 사건을 만들지 않음")
		return
	}

	line(w, "사건", fmt.Sprintf("%s · 최초 감지 %s", inc.ID, inc.DetectedAt.UTC().Format(time.RFC3339)))
	line(w, "증상 서명", inc.Signature)

	took := fmt.Sprintf("LLM %d회 · %s", d.LLMCalls, roundElapsed(elapsed))
	if d.Layer == "" {
		writeUndetermined(w, c, d, took)
		return
	}
	line(w, "판정", label(layerLabels, d.Layer)+" · "+took)
	line(w, "장애 유형", label(faultLabels, d.FaultType))
	line(w, "심각도", label(severityLabels, d.Severity))
	lines(w, "근거", d.Evidence, func(ref diag.EvidenceRef) string { return evidenceText(c, ref) })
	for i, cf := range d.Causes {
		name := ""
		if i == 0 {
			name = "원인 후보"
		}
		line(w, name, causeText(c, i+1, cf))
	}
	if d.Summary != "" {
		line(w, "설명", d.Summary)
		lines(w, "요약 경고", d.SummaryWarnings, func(s string) string { return s })
	}

	line(w, "권고 조치", actionText(d, false))
	lines(w, "사전 조건", d.Preconditions, preconditionText)
	if path := executionPath(inc, d); path != "" {
		line(w, "실행 경로", path)
	}
	writeInference(w, d)
}

// actionText shows the recommended action with what qualifies it. Brief
// keeps only a note's first clause, for the summary.
func actionText(d *diag.Diagnosis, brief bool) string {
	action, qualifier := actionParts(d, brief)
	if qualifier == "" {
		return action
	}
	return action + " — " + qualifier
}

// actionParts splits actionText into the action and what qualifies it.
func actionParts(d *diag.Diagnosis, brief bool) (action, qualifier string) {
	note := d.Note
	if brief {
		note, _, _ = strings.Cut(note, ":")
	}
	action = label(actionLabels, d.Action)
	switch {
	case d.HeldAction != "":
		qualifier = fmt.Sprintf("%s (%s)", note, label(actionLabels, d.HeldAction))
	case d.ApprovalRequired:
		qualifier = "운영자 승인 필요"
	default:
		qualifier = note
	}
	return action, qualifier
}

// writeSummary ends a run over several scenarios: one line each, then how
// many each layer confirmed and what the LLM calls cost.
func writeSummary(w io.Writer, recs []record) {
	fmt.Fprintf(w, "\n━━ 요약 · %d건\n", len(recs))
	width := 0
	for _, r := range recs {
		width = max(width, displayWidth(r.Scenario))
	}
	for _, r := range recs {
		fmt.Fprintf(w, "  %s%s  %s\n", r.Scenario, strings.Repeat(" ", width-displayWidth(r.Scenario)), summaryText(r))
	}
	fmt.Fprintf(w, "  %s\n", tally(recs).text())
}

// Outcome names for what no layer confirmed and for a healthy group, beside
// the layers' labels.
const (
	outcomeUndetermined = "미확정"
	outcomeHealthy      = "이상 없음"
)

// runTotals is what a run over several scenarios came to.
type runTotals struct {
	// counts is keyed by the layer's label or an outcome name.
	counts     map[string]int
	calls      int
	llm, total time.Duration
}

func tally(recs []record) runTotals {
	t := runTotals{counts: map[string]int{}}
	var llmMs, totalMs float64
	for _, r := range recs {
		totalMs += r.ElapsedMs
		d := r.Diagnosis
		switch {
		case d == nil:
			t.counts[outcomeHealthy]++
		case d.Layer == "":
			t.counts[outcomeUndetermined]++
		default:
			t.counts[label(layerLabels, d.Layer)]++
		}
		if d != nil {
			t.calls += d.LLMCalls
			if d.Inference != nil {
				llmMs += d.Inference.ElapsedMs
			}
		}
	}
	t.llm, t.total = roundElapsed(msDuration(llmMs)), roundElapsed(msDuration(totalMs))
	return t
}

// text is the totals on a line: the outcomes that occurred, then the LLM
// calls and the time taken.
func (t runTotals) text() string {
	var parts []string
	for _, k := range []string{label(layerLabels, diag.LayerRule), label(layerLabels, diag.LayerCorrelation),
		label(layerLabels, diag.LayerAI), outcomeUndetermined, outcomeHealthy} {
		if t.counts[k] > 0 {
			parts = append(parts, fmt.Sprintf("%s %d건", k, t.counts[k]))
		}
	}
	llm := fmt.Sprintf("LLM %d회", t.calls)
	if t.calls > 0 {
		llm += " " + t.llm.String()
	}
	return strings.Join(append(parts, llm, "전체 "+t.total.String()), " · ")
}

// summaryText is one scenario's outcome on a line.
func summaryText(r record) string {
	d := r.Diagnosis
	if d == nil {
		return outcomeHealthy
	}
	judged := outcomeUndetermined
	if d.Layer != "" {
		judged = label(layerLabels, d.Layer)
	}
	parts := []string{judged, fmt.Sprintf("LLM %d회", d.LLMCalls), roundElapsed(msDuration(r.ElapsedMs)).String(),
		label(severityLabels, d.Severity)}
	if d.Layer == "" {
		return strings.Join(append(parts, "AI 추론 미완료 ("+label(aiIncompleteLabels, d.AIIncomplete)+")"), " · ")
	}
	parts = append(parts, actionText(d, true))
	if len(d.Causes) > 0 {
		top := d.Causes[0]
		parts = append(parts, fmt.Sprintf("원인 후보 %d개, 1순위 %s (%.2f)", len(d.Causes), label(causeLabels, top.Cause), top.Confidence))
	}
	if v := d.Validation; v != nil && v.Evidence == diag.CheckPassed {
		parts = append(parts, "근거 검증 통과")
	}
	if n := len(d.SummaryWarnings); n > 0 {
		parts = append(parts, summaryWarningsText(n))
	}
	return strings.Join(parts, " · ")
}

// summaryWarningsText counts the summary's warnings, for the summary of a
// run.
func summaryWarningsText(n int) string { return fmt.Sprintf("요약 경고 %d건", n) }

func msDuration(ms float64) time.Duration { return time.Duration(ms * float64(time.Millisecond)) }

// writeUndetermined reports an incident no layer confirmed.
func writeUndetermined(w io.Writer, c *diag.Context, d *diag.Diagnosis, took string) {
	line(w, "판정", "미확정 · "+took)
	line(w, "", d.Undetermined)
	lines(w, "가까운 항목", d.NearMisses, func(m diag.NearMiss) string {
		return fmt.Sprintf("%s — 빠진 조건: %s", label(faultLabels, m.FaultType), strings.Join(m.Missing, ", "))
	})
	line(w, "심각도", label(severityLabels, d.Severity)+" "+provisionalText(c))
	line(w, "AI 추론", aiText(d))
	writeInference(w, d)
}

// provisionalText says where an unconfirmed incident's severity comes from.
func provisionalText(c *diag.Context) string {
	verdict, _ := c.Lookup("group.verdict")
	return fmt.Sprintf("(미확정: 프레임워크 판정 %s 기준)", verdict.Value)
}

// aiText says why the AI inference layer did not complete. A timeout needs
// no more than its label; the record keeps the call's error.
func aiText(d *diag.Diagnosis) string {
	s := "미완료 (" + label(aiIncompleteLabels, d.AIIncomplete) + ")"
	switch {
	case d.AIIncomplete == diag.AIOutOfScope:
		s += ": 사건의 조건에 해당하는 장애 유형이 원인 범위에 없음"
	case d.AIIncomplete == diag.AITimeout:
		s += ": AIOPS_LLM_TIMEOUT 안에 답이 없음"
	case d.Validation != nil && d.Validation.Detail != "":
		s += ": " + d.Validation.Detail
	case d.Inference != nil && d.Inference.Error != "":
		s += ": " + d.Inference.Error
	}
	return s
}

// writeInference reports the model call and how its answer fared, when there
// was a call.
func writeInference(w io.Writer, d *diag.Diagnosis) {
	if v := d.Validation; v != nil {
		line(w, "검증", fmt.Sprintf("구조 %s · 원인 범위 %s · 근거 %s",
			label(checkLabels, v.Schema), label(checkLabels, v.Scope), label(checkLabels, v.Evidence)))
	}
	if d.Inference != nil {
		line(w, "추론", inferenceText(d.Inference))
	}
}

// inferenceText describes a model call: model, input, time and tokens.
func inferenceText(inf *diag.Inference) string {
	s := fmt.Sprintf("%s · 입력 %s · %s", inf.Model, shortHash(inf.InputHash), roundElapsed(msDuration(inf.ElapsedMs)))
	if inf.PromptTokens > 0 || inf.CompletionTokens > 0 {
		s += fmt.Sprintf(" · 토큰 입력 %d / 출력 %d", inf.PromptTokens, inf.CompletionTokens)
	}
	if inf.Thought {
		s += " · 생각 부분 있음 (AIOPS_LLM_EXTRA_BODY로 끌 수 있는지 확인)"
	}
	return s
}

// roundElapsed rounds a duration for the report: to the microsecond while
// it is under a millisecond, as the rule layers take, else to the millisecond.
func roundElapsed(d time.Duration) time.Duration {
	if d < time.Millisecond {
		return d.Round(time.Microsecond)
	}
	return d.Round(time.Millisecond)
}

// shortHash shortens an input hash for the terminal; the record keeps it whole.
func shortHash(h string) string {
	const n = len("sha256:") + 12
	if len(h) > n {
		return h[:n] + "…"
	}
	return h
}

// causeText shows a ranked cause with its confidence and cited evidence.
func causeText(c *diag.Context, n int, cf diag.CauseFinding) string {
	refs := make([]string, len(cf.Evidence))
	for i, ref := range cf.Evidence {
		refs[i] = evidenceText(c, ref)
	}
	return fmt.Sprintf("%d. %s (%.2f) — %s", n, label(causeLabels, cf.Cause), cf.Confidence, strings.Join(refs, ", "))
}

// executionPath says how an approved action would be carried out. The agent
// does not carry it out.
func executionPath(inc diag.Incident, d *diag.Diagnosis) string {
	if !d.ApprovalRequired {
		return ""
	}
	switch d.Action {
	case diag.ActionFailover:
		return fmt.Sprintf("aiha-framework ha failover %s --incident %s --approved-by <승인자> "+
			"--fenced-instance <정지한 인스턴스> --fence-method <stop|terminate> --accept-data-loss", inc.GroupName, inc.ID)
	case diag.ActionRestartService:
		return "노드 작업 — 작업 종류 추가 예정"
	default:
		return ""
	}
}

func preconditionText(p diag.Precondition) string {
	s := fmt.Sprintf("[%s] %s", label(preconditionStatusLabels, p.Status), label(preconditionLabels, p.Code))
	if p.Detail != "" {
		s += ": " + p.Detail
	}
	return s
}

// evidenceText shows a cited item, marking a stale value and prototype-only
// input.
func evidenceText(c *diag.Context, ref diag.EvidenceRef) string {
	s := ref.ID + " = " + ref.Value
	for _, m := range evidenceMarks(c, ref) {
		s += " (" + m + ")"
	}
	return s
}

// evidenceMarks are the remarks on a cited item: a stale value, prototype-only
// input.
func evidenceMarks(c *diag.Context, ref diag.EvidenceRef) []string {
	e, ok := c.Lookup(ref.ID)
	if !ok {
		return nil
	}
	var marks []string
	if e.Stale {
		marks = append(marks, "오래됨")
	}
	if e.Source == diag.SourceObservation {
		marks = append(marks, "프로토타입 입력")
	}
	return marks
}

// label returns a code's Korean label, or the code itself when it has none.
func label[K ~string](labels map[K]string, code K) string {
	if s, ok := labels[code]; ok {
		return s
	}
	return string(code)
}

// lines writes items under one label, the label on the first line only.
func lines[T any](w io.Writer, name string, items []T, text func(T) string) {
	for i, item := range items {
		if i > 0 {
			name = ""
		}
		line(w, name, text(item))
	}
}

// line writes a labelled line, padding the label by display width.
func line(w io.Writer, name, value string) {
	fmt.Fprintf(w, "  %s%s%s\n", name, strings.Repeat(" ", max(labelWidth-displayWidth(name), 1)), value)
}

// displayWidth is how many terminal columns a string takes: Hangul takes two.
func displayWidth(s string) int {
	width := 0
	for _, r := range s {
		if unicode.Is(unicode.Hangul, r) {
			width += 2
		} else {
			width++
		}
	}
	return width
}
