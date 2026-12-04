package cmd

import (
	"bytes"
	_ "embed"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/aiops/diag"
)

// The HTML report shows a run on one page for a demo: the layers' outcomes up
// front, then each incident as the text report gives it. It is one file with
// nothing to fetch, to open from disk or pass around.

//go:embed report.html.tmpl
var htmlSource string

var htmlTemplate = template.Must(template.New("report").Parse(htmlSource))

// reportItem is one scenario's outcome with the context it was diagnosed
// from, which the report needs to mark its evidence.
type reportItem struct {
	rec record
	c   *diag.Context
}

type htmlPage struct {
	Generated string
	// Model is the model the AI inference layer called; empty when it was off.
	Model  string
	Totals string
	Flow   htmlFlow
	Items  []htmlItem
}

// htmlFlow counts what each layer confirmed, for the page's head.
type htmlFlow struct {
	Rule, Correlation, AI, Undetermined, Healthy, Calls int
	LLM                                                 string
}

type htmlItem struct {
	Anchor, Scenario, Group string
	Healthy                 bool

	IncidentID, DetectedAt, Signature string
	Layer, LayerClass                 string
	Severity, SeverityClass           string
	Took                              string
	LLMCalls                          int

	Fault           string
	Evidence        []htmlEvidence
	Causes          []htmlCause
	Summary         string
	SummaryWarnings []string
	Action          string
	Qualifier       string
	QualifierWarn   bool
	// Brief is the action as the summary table gives it, with the top cause
	// when the AI inference layer ranked some and how many warnings its
	// summary has.
	Brief         string
	Preconditions []htmlPrecondition
	ExecPath      string

	Undetermined string
	Provisional  string
	NearMisses   []string
	AI           string

	Validation []htmlCheck
	Inference  string
}

type htmlEvidence struct {
	ID, Value string
	Marks     []string
}

type htmlCause struct {
	Rank       int
	Label      string
	Confidence string
	Percent    int
	Evidence   []htmlEvidence
}

type htmlPrecondition struct {
	Status, StatusClass, Label, Detail string
}

type htmlCheck struct {
	Name, Result, Class string
}

// writeHTML writes the run's report as one HTML page.
func writeHTML(path, model string, items []reportItem) error {
	recs := make([]record, len(items))
	page := htmlPage{Generated: time.Now().Format("2006-01-02 15:04:05 MST"), Model: model}
	for i, it := range items {
		recs[i] = it.rec
		page.Items = append(page.Items, htmlItemOf(i+1, it))
	}
	t := tally(recs)
	page.Totals = t.text()
	page.Flow = htmlFlow{
		Rule:         t.counts[label(layerLabels, diag.LayerRule)],
		Correlation:  t.counts[label(layerLabels, diag.LayerCorrelation)],
		AI:           t.counts[label(layerLabels, diag.LayerAI)],
		Undetermined: t.counts[outcomeUndetermined],
		Healthy:      t.counts[outcomeHealthy],
		Calls:        t.calls,
		LLM:          t.llm.String(),
	}

	var buf bytes.Buffer
	if err := htmlTemplate.Execute(&buf, page); err != nil {
		return fmt.Errorf("failed to render the HTML report: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("failed to create the HTML report's directory: %w", err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("failed to write the HTML report: %w", err)
	}
	return nil
}

func htmlItemOf(n int, it reportItem) htmlItem {
	c, r, d := it.c, it.rec, it.rec.Diagnosis
	h := htmlItem{Anchor: fmt.Sprintf("s%d", n), Scenario: r.Scenario, Group: c.Incident.GroupName}
	if d == nil {
		h.Healthy = true
		return h
	}

	inc := c.Incident
	h.IncidentID = inc.ID
	h.DetectedAt = inc.DetectedAt.UTC().Format(time.RFC3339)
	h.Signature = inc.Signature
	h.Took = roundElapsed(msDuration(r.ElapsedMs)).String()
	h.LLMCalls = d.LLMCalls
	h.Severity, h.SeverityClass = label(severityLabels, d.Severity), string(d.Severity)

	if v := d.Validation; v != nil {
		h.Validation = []htmlCheck{
			{Name: "구조", Result: label(checkLabels, v.Schema), Class: string(v.Schema)},
			{Name: "원인 범위", Result: label(checkLabels, v.Scope), Class: string(v.Scope)},
			{Name: "근거", Result: label(checkLabels, v.Evidence), Class: string(v.Evidence)},
		}
	}
	if d.Inference != nil {
		h.Inference = inferenceText(d.Inference)
	}

	if d.Layer == "" {
		h.Layer, h.LayerClass = outcomeUndetermined, "none"
		h.Undetermined = d.Undetermined
		h.Provisional = provisionalText(c)
		for _, m := range d.NearMisses {
			h.NearMisses = append(h.NearMisses, fmt.Sprintf("%s — 빠진 조건: %s", label(faultLabels, m.FaultType), strings.Join(m.Missing, ", ")))
		}
		h.AI = aiText(d)
		return h
	}

	h.Layer, h.LayerClass = label(layerLabels, d.Layer), string(d.Layer)
	h.Fault = label(faultLabels, d.FaultType)
	h.Evidence = htmlEvidenceOf(c, d.Evidence)
	for i, cf := range d.Causes {
		h.Causes = append(h.Causes, htmlCause{
			Rank:       i + 1,
			Label:      label(causeLabels, cf.Cause),
			Confidence: fmt.Sprintf("%.2f", cf.Confidence),
			Percent:    int(cf.Confidence*100 + 0.5),
			Evidence:   htmlEvidenceOf(c, cf.Evidence),
		})
	}
	h.Summary, h.SummaryWarnings = d.Summary, d.SummaryWarnings
	h.Action, h.Qualifier = actionParts(d, false)
	h.Brief = actionText(d, true)
	if len(d.Causes) > 0 {
		top := d.Causes[0]
		h.Brief += fmt.Sprintf(" · 1순위 %s (%.2f)", label(causeLabels, top.Cause), top.Confidence)
	}
	if n := len(d.SummaryWarnings); n > 0 {
		h.Brief += " · " + summaryWarningsText(n)
	}
	h.QualifierWarn = d.ApprovalRequired || d.HeldAction != ""
	for _, p := range d.Preconditions {
		h.Preconditions = append(h.Preconditions, htmlPrecondition{
			Status:      label(preconditionStatusLabels, p.Status),
			StatusClass: string(p.Status),
			Label:       label(preconditionLabels, p.Code),
			Detail:      p.Detail,
		})
	}
	h.ExecPath = executionPath(inc, d)
	return h
}

func htmlEvidenceOf(c *diag.Context, refs []diag.EvidenceRef) []htmlEvidence {
	out := make([]htmlEvidence, len(refs))
	for i, ref := range refs {
		out[i] = htmlEvidence{ID: ref.ID, Value: ref.Value, Marks: evidenceMarks(c, ref)}
	}
	return out
}
