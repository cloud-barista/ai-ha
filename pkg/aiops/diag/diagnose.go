package diag

import "context"

// Layer is the layer that confirmed a diagnosis.
type Layer string

// Layers, in the order they are tried.
const (
	LayerRule        Layer = "rule"
	LayerCorrelation Layer = "correlation"
	LayerAI          Layer = "ai"
)

// Why the AI inference layer did not complete. The rule and correlation
// results, and the provisional severity, stand either way.
const (
	// AIDisabled: no LLM is configured, or it was turned off for the run.
	AIDisabled = "disabled"
	// AIOutOfScope: none of the incident's conditions bring a fault type
	// into the cause scope, so there was nothing to ask the model to rank.
	AIOutOfScope = "out_of_scope"
	// AITimeout: the model did not answer within AIOPS_LLM_TIMEOUT.
	AITimeout = "timeout"
	// AIError: the call failed.
	AIError = "error"
	// AIRejected: the answer failed validation.
	AIRejected = "rejected"
)

// Diagnosis is a diagnosis result, the same whichever layer confirmed it, so
// that what uses it need not know which did.
type Diagnosis struct {
	IncidentID string `json:"incidentId"`
	Signature  string `json:"signature"`
	// Layer is empty when no layer confirmed the fault.
	Layer Layer `json:"layer,omitempty"`
	// AIIncomplete says why the AI inference layer, needed because the
	// earlier layers did not confirm, did not complete.
	AIIncomplete string    `json:"aiIncomplete,omitempty"`
	FaultType    FaultType `json:"faultType,omitempty"`
	// Severity is the confirmed fault's, or, while no layer has confirmed
	// one, the framework verdict's (provisionalSeverity). A fault the AI
	// inference layer confirms takes the more severe of the two.
	Severity Severity `json:"severity"`
	// Evidence is what a rule or correlation decision rests on. The AI
	// inference layer cites evidence for each cause instead.
	Evidence []EvidenceRef `json:"evidence,omitempty"`
	// Causes are the AI inference layer's candidate causes, most likely
	// first, and Summary its explanation for the operator.
	Causes  []CauseFinding `json:"causes,omitempty"`
	Summary string         `json:"summary,omitempty"`
	// SummaryWarnings are what the summary has that the prompt asks it to
	// leave out (checkSummary). They do not reject the answer.
	SummaryWarnings []string `json:"summaryWarnings,omitempty"`
	// Action is what the agent recommends. HeldAction is the fault's own
	// action when an unmet precondition held it back and Action became
	// investigate instead.
	Action           Action         `json:"action,omitempty"`
	HeldAction       Action         `json:"heldAction,omitempty"`
	ApprovalRequired bool           `json:"approvalRequired,omitempty"`
	Preconditions    []Precondition `json:"preconditions,omitempty"`
	// Note qualifies the action for the operator.
	Note string `json:"note,omitempty"`
	// Undetermined says why no layer confirmed, and NearMisses which
	// correlation entries came close.
	Undetermined string     `json:"undetermined,omitempty"`
	NearMisses   []NearMiss `json:"nearMisses,omitempty"`
	// Validation and Inference record the AI inference layer's call, when
	// there was one.
	Validation *Validation `json:"validation,omitempty"`
	Inference  *Inference  `json:"inference,omitempty"`
	// LLMCalls is how many times the diagnosis called the LLM.
	LLMCalls int `json:"llmCalls"`
}

// Diagnose diagnoses an incident, trying the layers in order and stopping at
// the first that confirms. A nil model leaves the AI inference layer off. The
// error is the run being cancelled.
func Diagnose(ctx context.Context, c *Context, m Completer) (Diagnosis, error) {
	d := Diagnosis{IncidentID: c.Incident.ID, Signature: c.Incident.Signature}

	if ft, refs, ok := applyRules(c); ok {
		confirm(c, &d, LayerRule, ft, faults[ft].action, refs)
		return d, nil
	}
	ft, refs, misses, ok := applyCorrelations(c)
	if ok {
		confirm(c, &d, LayerCorrelation, ft, faults[ft].action, refs)
		return d, nil
	}

	d.Severity = provisionalSeverity(c.verdict)
	d.NearMisses = misses
	if len(misses) > 0 {
		d.Undetermined = "상관 판정 표에서 조건을 모두 만족하는 항목이 없음"
	} else {
		d.Undetermined = "규칙·상관 판정 표에 해당하는 조건이 없음"
	}

	scope := scopeFor(c)
	switch {
	case len(scope) == 0:
		d.AIIncomplete = AIOutOfScope
	case m == nil:
		d.AIIncomplete = AIDisabled
	default:
		if err := infer(ctx, c, &d, scope, m); err != nil {
			return d, err
		}
	}
	return d, nil
}

// confirm fills a diagnosis from a confirmed fault and the action recommended
// for it, checking the action's preconditions. An unmet precondition holds
// the action back: the agent then recommends investigation instead of asking
// for approval.
func confirm(c *Context, d *Diagnosis, layer Layer, ft FaultType, action Action, refs []EvidenceRef) {
	f := faults[ft]
	d.Layer = layer
	d.FaultType = ft
	d.Severity = f.severity
	if layer == LayerAI {
		// The AI inference layer narrows the causes down; it does not overrule
		// the framework's verdict, so it never lowers the provisional severity.
		d.Severity = moreSevere(f.severity, provisionalSeverity(c.verdict))
	}
	d.Evidence = refs
	d.Action = action
	d.Note = f.note
	d.Preconditions = preconditions(c, action)

	for _, p := range d.Preconditions {
		if p.Status == PreconditionUnmet {
			d.HeldAction = action
			d.Action = ActionInvestigate
			d.Note = "사전 조건 불충족으로 보류"
			return
		}
	}
	d.ApprovalRequired = needsApproval(d.Action)
}
