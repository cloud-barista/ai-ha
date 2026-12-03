package cmd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloud-barista/ai-ha/pkg/aiops/diag"
)

// run executes the CLI with the developer's AIOPS_* settings cleared and every
// flag back at its default: cobra keeps flag values in package variables, so
// one run's flags would otherwise carry into the next.
func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	for _, name := range []string{
		"AIOPS_LLM_BASE_URL", "AIOPS_LLM_MODEL", "AIOPS_LLM_API_KEY_FILE", "AIOPS_LLM_OUTPUT",
		"AIOPS_LLM_EXTRA_BODY", "AIOPS_LLM_TIMEOUT", "AIOPS_LLM_MAX_TOKENS", "AIOPS_LLM_TEMPERATURE",
		"AIOPS_OUT_DIR", "AIOPS_LOG_LEVEL",
	} {
		t.Setenv(name, "")
	}
	for _, f := range []string{"log-level", "format", "out", "no-llm", "html", "llm-base-url", "llm-model", "llm-output", "llm-timeout"} {
		flag := diagnoseCmd.Flags().Lookup(f)
		if flag == nil {
			flag = rootCmd.PersistentFlags().Lookup(f)
		}
		if err := flag.Value.Set(flag.DefValue); err != nil {
			t.Fatalf("reset --%s: %v", f, err)
		}
		flag.Changed = false
	}
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetArgs(args)
	err := rootCmd.Execute()
	return out.String(), err
}

func scenarioPath(name string) string {
	return filepath.Join("..", "scenarios", name)
}

var scenarioFiles = []string{"s1-split-brain.json", "s2-primary-down.json", "s3-mgmt-link-lost.json", "s4-api-degraded.json"}

func parseRecords(t *testing.T, data string) []record {
	t.Helper()
	var recs []record
	sc := bufio.NewScanner(strings.NewReader(data))
	for sc.Scan() {
		var r record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		recs = append(recs, r)
	}
	return recs
}

// The demo's scenarios give the results the demo shows. Without an LLM server
// S4 stays unconfirmed; llm_test.go runs it with one.
func TestScenarios(t *testing.T) {
	out := t.TempDir()
	args := []string{"diagnose", "--format", "json", "--out", out}
	for _, f := range scenarioFiles {
		args = append(args, scenarioPath(f))
	}
	stdout, err := run(t, args...)
	if err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	recs := parseRecords(t, stdout)
	if len(recs) != len(scenarioFiles) {
		t.Fatalf("%d records for %d scenarios", len(recs), len(scenarioFiles))
	}

	want := []struct {
		signature string
		layer     diag.Layer
		fault     diag.FaultType
		severity  diag.Severity
		action    diag.Action
		approval  bool
	}{
		{"both_primary+link_down_persistent+standby_service_running", diag.LayerRule, diag.FaultSplitBrain,
			diag.SeverityCritical, diag.ActionInvestigate, false},
		{"link_down_persistent+primary_report_lost", diag.LayerCorrelation, diag.FaultPrimaryNodeDown,
			diag.SeverityCritical, diag.ActionFailover, true},
		{"primary_report_lost", diag.LayerCorrelation, diag.FaultMgmtLinkLost,
			diag.SeverityWarning, diag.ActionInvestigate, false},
		{"primary_health_failed", "", "", diag.SeverityWarning, "", false},
	}
	for i, w := range want {
		d := recs[i].Diagnosis
		if d == nil {
			t.Errorf("%s: no diagnosis", scenarioFiles[i])
			continue
		}
		if d.Signature != w.signature || d.Layer != w.layer || d.FaultType != w.fault ||
			d.Severity != w.severity || d.Action != w.action || d.ApprovalRequired != w.approval ||
			d.HeldAction != "" || d.LLMCalls != 0 {
			t.Errorf("%s: diagnosis = %+v", scenarioFiles[i], *d)
		}
		if w.layer == "" && d.AIIncomplete != diag.AIDisabled {
			t.Errorf("%s: aiIncomplete = %q, want %q", scenarioFiles[i], d.AIIncomplete, diag.AIDisabled)
		}
	}

	// The record file keeps what was printed.
	data, err := os.ReadFile(filepath.Join(out, recordFile))
	if err != nil {
		t.Fatalf("read records: %v", err)
	}
	kept := parseRecords(t, string(data))
	if len(kept) != len(recs) {
		t.Fatalf("%d records kept, %d printed", len(kept), len(recs))
	}
	for i := range kept {
		if kept[i].Diagnosis.IncidentID != recs[i].Diagnosis.IncidentID || kept[i].RecordedAt.IsZero() {
			t.Errorf("record %d kept as %+v", i, kept[i])
		}
	}
}

// Records are appended, so a second run keeps the first run's.
func TestRecordsAreAppended(t *testing.T) {
	out := t.TempDir()
	for range 2 {
		if _, err := run(t, "diagnose", "--out", out, scenarioPath("s1-split-brain.json")); err != nil {
			t.Fatalf("diagnose: %v", err)
		}
	}
	data, err := os.ReadFile(filepath.Join(out, recordFile))
	if err != nil {
		t.Fatalf("read records: %v", err)
	}
	if n := len(parseRecords(t, string(data))); n != 2 {
		t.Fatalf("%d records after two runs, want 2", n)
	}
}

// A group judged ok makes no incident and leaves no record.
func TestHealthyGroupIsNotRecorded(t *testing.T) {
	healthy := strings.Replace(readFile(t, scenarioPath("s4-api-degraded.json")), `"verdict": "error"`, `"verdict": "ok"`, 1)
	healthy = strings.Replace(healthy,
		`{ "code": "primary_health_failed", "severity": "error", "node": "primary", "message": "The health API on the primary answered 503" }`, "", 1)
	path := filepath.Join(t.TempDir(), "healthy.json")
	if err := os.WriteFile(path, []byte(healthy), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	out := t.TempDir()
	stdout, err := run(t, "diagnose", "--out", out, path)
	if err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	if !strings.Contains(stdout, "이상 없음") {
		t.Errorf("report:\n%s", stdout)
	}
	data, err := os.ReadFile(filepath.Join(out, recordFile))
	if err != nil {
		t.Fatalf("read records: %v", err)
	}
	if len(data) != 0 {
		t.Errorf("records = %s, want none", data)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func TestTextReport(t *testing.T) {
	out, err := run(t, "diagnose", "--out", t.TempDir(), scenarioPath("s1-split-brain.json"),
		scenarioPath("s2-primary-down.json"), scenarioPath("s3-mgmt-link-lost.json"), scenarioPath("s4-api-degraded.json"))
	if err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	for _, want := range []string{
		"규칙 판정 · LLM 0회", "split-brain", "운영자 조사 — 자동 조치 금지",
		"상관 판정 · LLM 0회", "대기 환경 전환 — 운영자 승인 필요", "[충족] 장애 전환 가능 상태",
		"[확인 불가] 운영 노드 펜싱", "aiha-framework ha failover inference-ha --incident inc-",
		"관리망 단절 또는 에이전트 정지", "전환 대상 아님",
		"미확정 · LLM 0회", "경고 (미확정: 프레임워크 판정 error 기준)", "AI 추론    미완료 (꺼짐)",
		// The summary after several scenarios.
		"━━ 요약 · 4건", "S1 split-brain     규칙 판정 · LLM 0회 · ", " · 긴급 · 운영자 조사 — 자동 조치 금지",
		" · 경고 · 운영자 조사 — 전환 대상 아님\n", "S4 API 오류·지연   미확정 · LLM 0회 · ",
		" · 경고 · AI 추론 미완료 (꺼짐)\n", "규칙 판정 1건 · 상관 판정 2건 · 미확정 1건 · LLM 0회 · 전체 ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
}

func TestDiagnoseRefusesBadOptions(t *testing.T) {
	if _, err := run(t, "diagnose", "--format", "xml", "--out", t.TempDir(), scenarioPath("s1-split-brain.json")); err == nil {
		t.Error("ran with --format xml")
	}
	if _, err := run(t, "diagnose", "--format", "text", "--out", "", scenarioPath("s1-split-brain.json")); err == nil {
		t.Error("ran with an empty --out")
	}
}

// Every code the diagnosis can produce has a Korean label.
func TestLabelsCoverTheCodes(t *testing.T) {
	for _, s := range []diag.Severity{diag.SeverityCritical, diag.SeverityWarning, diag.SeverityCaution, diag.SeverityInfo} {
		if _, ok := severityLabels[s]; !ok {
			t.Errorf("no label for severity %s", s)
		}
	}
	for _, a := range []diag.Action{diag.ActionObserve, diag.ActionRestartService, diag.ActionFailover,
		diag.ActionRestoreFromBackup, diag.ActionInvestigate} {
		if _, ok := actionLabels[a]; !ok {
			t.Errorf("no label for action %s", a)
		}
	}
	for _, f := range []diag.FaultType{diag.FaultSplitBrain, diag.FaultPrimaryNodeDown, diag.FaultMgmtLinkLost,
		diag.FaultPrimaryServiceStopped, diag.FaultAPIDegraded} {
		if _, ok := faultLabels[f]; !ok {
			t.Errorf("no label for fault %s", f)
		}
	}
	for _, c := range []diag.Cause{diag.CauseModelLoadFailed, diag.CauseDeviceMemoryExhausted, diag.CauseOverload,
		diag.CauseAbnormalExit, diag.CauseOutOfMemory, diag.CauseMisconfiguration} {
		if _, ok := causeLabels[c]; !ok {
			t.Errorf("no label for cause %s", c)
		}
	}
	for _, r := range []string{diag.AIDisabled, diag.AIOutOfScope, diag.AITimeout, diag.AIError, diag.AIRejected} {
		if _, ok := aiIncompleteLabels[r]; !ok {
			t.Errorf("no label for AI outcome %s", r)
		}
	}
	for _, r := range []diag.CheckResult{diag.CheckPassed, diag.CheckFailed, diag.CheckSkipped} {
		if _, ok := checkLabels[r]; !ok {
			t.Errorf("no label for check result %s", r)
		}
	}
	for _, l := range []diag.Layer{diag.LayerRule, diag.LayerCorrelation, diag.LayerAI} {
		if _, ok := layerLabels[l]; !ok {
			t.Errorf("no label for layer %s", l)
		}
	}
	for _, p := range []string{diag.PreFailoverPending, diag.PreStandbyReady, diag.PrePrimaryFenced,
		diag.PreStandbyDataCurrent, diag.PrePrimaryReportFresh, diag.PreRestartsWithinLimit} {
		if _, ok := preconditionLabels[p]; !ok {
			t.Errorf("no label for precondition %s", p)
		}
	}
	for _, s := range []diag.PreconditionStatus{diag.PreconditionMet, diag.PreconditionUnmet, diag.PreconditionUnverifiable} {
		if _, ok := preconditionStatusLabels[s]; !ok {
			t.Errorf("no label for precondition status %s", s)
		}
	}
}
