package diag

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/aiops/llm"
	"github.com/rs/zerolog/log"
)

// Completer asks a model for an answer; llm.Client is one.
type Completer interface {
	Complete(ctx context.Context, req llm.Request) (*llm.Reply, error)
	// Model is the model ID asked for, recorded with the diagnosis.
	Model() string
}

// CauseFinding is one ranked cause and the evidence the model cited for it.
type CauseFinding struct {
	Cause      Cause         `json:"cause"`
	Confidence float64       `json:"confidence"`
	Evidence   []EvidenceRef `json:"evidence"`
}

// CheckResult is the outcome of one check of a model's answer.
type CheckResult string

// Check outcomes.
const (
	CheckPassed CheckResult = "passed"
	CheckFailed CheckResult = "failed"
	// CheckSkipped: an earlier check failed, so this one was not run.
	CheckSkipped CheckResult = "skipped"
)

// Validation is how a model's answer fared, checked in this order: its
// structure, then whether it stays in the cause scope, then whether its
// evidence is in the input with the same values.
type Validation struct {
	Schema   CheckResult `json:"schema"`
	Scope    CheckResult `json:"scope"`
	Evidence CheckResult `json:"evidence"`
	// Detail says what the failed check found.
	Detail string `json:"detail,omitempty"`
}

// Inference records a call to the model.
type Inference struct {
	Model string `json:"model"`
	// InputHash identifies the diagnosis context sent, so that results can be
	// compared across models and prompt changes.
	InputHash        string  `json:"inputHash"`
	ElapsedMs        float64 `json:"elapsedMs"`
	PromptTokens     int     `json:"promptTokens,omitempty"`
	CompletionTokens int     `json:"completionTokens,omitempty"`
	// Thought reports that the model thought before answering, which costs
	// time and tokens: see AIOPS_LLM_EXTRA_BODY.
	Thought bool `json:"thought,omitempty"`
	// Error is why the call failed.
	Error string `json:"error,omitempty"`
}

// systemPrompt tells the model its part. The answer's shape is spelled out
// as well as sent as a schema, for servers that cannot hold a model to one.
const systemPrompt = `You are the AI inference step of an HA support agent for an AI inference service. The service runs on a primary node and is replicated to a standby node. The agent's rule and correlation tables could not confirm the incident in the user message, so you rank its likely causes for the operator.

The user message is the diagnosis context as JSON:
- incident: the incident and the events grouped into it
- target: the service being protected
- evidence: the items you may cite, each with an id and a value. An item marked stale is old. Source "observation" is input given for this prototype only
- ruleFindings: why the rule and correlation tables could not confirm. These are settled facts; do not judge them again
- scope: the fault types you may choose from, each with its candidate causes, the actions you may recommend, and what tells its causes apart

Answer with one JSON object and nothing else:
{"faultType": "<a faultType from scope>",
 "causes": [{"cause": "<a cause of that fault type>", "confidence": <number from 0 to 1>,
             "evidence": [{"id": "<evidence id>", "value": "<its value>"}]}],
 "action": "<an action of that fault type>",
 "summary": "<summary>"}

Rules:
- Use only codes from scope. Rank every cause of the fault type you choose, each once, most likely first.
- For each cause, cite the evidence items that bear on it, for or against, copying each id and value exactly as given. A citation holds only id and value: leave out the item's other fields.
- Confidence is how strongly the evidence supports the cause. When the evidence does not tell the causes apart, give low confidences and recommend investigate.
- summary: in Korean, at most three sentences, telling the operator what is most likely wrong and what to check first. Suggest no action outside the fault type's actions. Do not use Chinese or Japanese characters.`

// aiInput is the diagnosis context the model is given, without the parts the
// prototype does not have.
type aiInput struct {
	Incident Incident     `json:"incident"`
	Target   Target       `json:"target"`
	Evidence []Evidence   `json:"evidence"`
	Findings ruleFindings `json:"ruleFindings"`
	Scope    []ScopeEntry `json:"scope"`
}

type ruleFindings struct {
	Undetermined string     `json:"undetermined"`
	NearMisses   []NearMiss `json:"nearMisses,omitempty"`
}

// answer is what the model is asked to give.
type answer struct {
	FaultType FaultType     `json:"faultType"`
	Causes    []answerCause `json:"causes"`
	Action    Action        `json:"action"`
	Summary   string        `json:"summary"`
}

type answerCause struct {
	Cause Cause `json:"cause"`
	// Confidence is a pointer so that a missing one is told from zero.
	Confidence *float64   `json:"confidence"`
	Evidence   []citation `json:"evidence"`
}

// citation is an evidence reference in an answer. Only its id and value are
// read: a model not held to a schema may copy the evidence item's other
// fields along with them, and what is checked is that the id and value match
// the input.
type citation EvidenceRef

// UnmarshalJSON reads the id and value and ignores the rest, whatever the
// decoder around it refuses.
func (c *citation) UnmarshalJSON(data []byte) error {
	var ref struct {
		ID    string `json:"id"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(data, &ref); err != nil {
		return err
	}
	*c = citation{ID: ref.ID, Value: ref.Value}
	return nil
}

// infer runs the AI inference layer on an incident the earlier layers left
// unconfirmed, confirming it when the answer passes validation. Its error is
// the run being cancelled; every other failure is recorded in the diagnosis.
func infer(ctx context.Context, c *Context, d *Diagnosis, scope []ScopeEntry, m Completer) error {
	input, err := json.Marshal(aiInput{
		Incident: c.Incident,
		Target:   c.Target,
		Evidence: c.Evidence,
		Findings: ruleFindings{Undetermined: d.Undetermined, NearMisses: d.NearMisses},
		Scope:    scope,
	})
	if err != nil {
		return fmt.Errorf("failed to encode the diagnosis context: %w", err)
	}
	sum := sha256.Sum256(input)
	inf := &Inference{Model: m.Model(), InputHash: "sha256:" + hex.EncodeToString(sum[:])}
	d.Inference = inf
	d.LLMCalls++

	start := time.Now()
	reply, err := m.Complete(ctx, llm.Request{
		System:     systemPrompt,
		User:       string(input),
		SchemaName: "diagnosis",
		Schema:     answerSchema(c, scope),
	})
	inf.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("diagnosis cancelled: %w", ctx.Err())
		}
		inf.Error = err.Error()
		d.AIIncomplete = AIError
		if errors.Is(err, context.DeadlineExceeded) {
			d.AIIncomplete = AITimeout
		}
		return nil
	}
	inf.PromptTokens, inf.CompletionTokens, inf.Thought = reply.PromptTokens, reply.CompletionTokens, reply.Thought

	ans, v := validate(c, scope, reply)
	d.Validation = &v
	if ans == nil {
		d.AIIncomplete = AIRejected
		log.Debug().Str("incidentId", d.IncidentID).Str("detail", v.Detail).Str("answer", reply.Content).
			Msg("Rejected the model's answer")
		return nil
	}

	for _, ac := range ans.Causes {
		refs := make([]EvidenceRef, len(ac.Evidence))
		for i, ci := range ac.Evidence {
			refs[i] = EvidenceRef(ci)
		}
		d.Causes = append(d.Causes, CauseFinding{Cause: ac.Cause, Confidence: *ac.Confidence, Evidence: refs})
	}
	slices.SortStableFunc(d.Causes, func(a, b CauseFinding) int { return cmp.Compare(b.Confidence, a.Confidence) })
	d.Summary = strings.TrimSpace(ans.Summary)
	// validate has checked that the fault type is in scope.
	d.SummaryWarnings = checkSummary(d.Summary, scope[scopeIndex(scope, ans.FaultType)].Actions)
	d.Undetermined = ""
	confirm(c, d, LayerAI, ans.FaultType, ans.Action, nil)
	return nil
}

// answerSchema is the answer's JSON schema, with the codes narrowed to the
// incident's scope and its evidence, and as many causes as a fault type in
// scope has. Numeric bounds are left to validate: not every engine's grammar
// backend enforces them.
func answerSchema(c *Context, scope []ScopeEntry) map[string]any {
	var faultTypes, causes, actions []string
	fewest, most := len(scope[0].Causes), 0
	for _, e := range scope {
		fewest, most = min(fewest, len(e.Causes)), max(most, len(e.Causes))
		faultTypes = appendNew(faultTypes, string(e.FaultType))
		for _, ca := range e.Causes {
			causes = appendNew(causes, string(ca))
		}
		for _, a := range e.Actions {
			actions = appendNew(actions, string(a))
		}
	}
	ids := make([]string, 0, len(c.Evidence))
	for _, e := range c.Evidence {
		ids = append(ids, e.ID)
	}
	str := func(enum []string) map[string]any { return map[string]any{"type": "string", "enum": enum} }
	object := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	evidence := object(map[string]any{"id": str(ids), "value": map[string]any{"type": "string"}}, "id", "value")
	cause := object(map[string]any{
		"cause":      str(causes),
		"confidence": map[string]any{"type": "number"},
		"evidence":   map[string]any{"type": "array", "minItems": 1, "items": evidence},
	}, "cause", "confidence", "evidence")
	return object(map[string]any{
		"faultType": str(faultTypes),
		"causes":    map[string]any{"type": "array", "minItems": fewest, "maxItems": most, "items": cause},
		"action":    str(actions),
		"summary":   map[string]any{"type": "string"},
	}, "faultType", "causes", "action", "summary")
}

func appendNew(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

// validate checks a model's answer, returning it only when it passes every
// check. Whatever the output mode, the answer is checked here: a server may
// not hold the model to the schema, or may not have been asked to.
func validate(c *Context, scope []ScopeEntry, reply *llm.Reply) (*answer, Validation) {
	v := Validation{Schema: CheckFailed, Scope: CheckSkipped, Evidence: CheckSkipped}
	if reply.FinishReason == "length" {
		v.Detail = "답이 출력 토큰 상한(AIOPS_LLM_MAX_TOKENS)에서 잘림"
		return nil, v
	}
	ans, err := decodeAnswer(reply.Content)
	if err != nil {
		v.Detail = "구조 불일치: " + err.Error()
		return nil, v
	}
	v.Schema, v.Scope = CheckPassed, CheckFailed

	if err := inScope(ans, scope); err != nil {
		v.Detail = "원인 범위 밖: " + err.Error()
		return nil, v
	}
	v.Scope, v.Evidence = CheckPassed, CheckFailed

	for _, ac := range ans.Causes {
		for _, ref := range ac.Evidence {
			e, ok := c.Lookup(ref.ID)
			if !ok {
				v.Detail = fmt.Sprintf("근거 불일치: %s 항목이 입력에 없음", ref.ID)
				return nil, v
			}
			if strings.TrimSpace(ref.Value) != e.Value {
				v.Detail = fmt.Sprintf("근거 불일치: %s 인용값 %q, 입력값 %q", ref.ID, ref.Value, e.Value)
				return nil, v
			}
		}
	}
	v.Evidence = CheckPassed
	return ans, v
}

// decodeAnswer reads an answer, refusing fields it does not know, missing
// ones and anything after the object.
func decodeAnswer(content string) (*answer, error) {
	dec := json.NewDecoder(strings.NewReader(content))
	dec.DisallowUnknownFields()
	var ans answer
	if err := dec.Decode(&ans); err != nil {
		return nil, fmt.Errorf("JSON 해석 실패: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("JSON 객체 뒤에 다른 내용이 있음")
	}
	var missing []string
	if ans.FaultType == "" {
		missing = append(missing, "faultType")
	}
	if len(ans.Causes) == 0 {
		missing = append(missing, "causes")
	}
	if ans.Action == "" {
		missing = append(missing, "action")
	}
	if strings.TrimSpace(ans.Summary) == "" {
		missing = append(missing, "summary")
	}
	for i, ac := range ans.Causes {
		if ac.Cause == "" {
			missing = append(missing, fmt.Sprintf("causes[%d].cause", i))
		}
		if ac.Confidence == nil {
			missing = append(missing, fmt.Sprintf("causes[%d].confidence", i))
		} else if *ac.Confidence < 0 || *ac.Confidence > 1 {
			return nil, fmt.Errorf("causes[%d].confidence %v가 0~1 밖", i, *ac.Confidence)
		}
		if len(ac.Evidence) == 0 {
			missing = append(missing, fmt.Sprintf("causes[%d].evidence", i))
		}
		for j, ref := range ac.Evidence {
			if ref.ID == "" {
				missing = append(missing, fmt.Sprintf("causes[%d].evidence[%d].id", i, j))
			}
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("빠진 항목 %s", strings.Join(missing, ", "))
	}
	return &ans, nil
}

// inScope checks that the answer names a fault type in scope, ranks each of
// that type's causes once and nothing else, and recommends one of its
// actions.
func inScope(ans *answer, scope []ScopeEntry) error {
	i := scopeIndex(scope, ans.FaultType)
	if i < 0 {
		return fmt.Errorf("장애 유형 %s", ans.FaultType)
	}
	e := scope[i]
	seen := map[Cause]bool{}
	for _, ac := range ans.Causes {
		if !slices.Contains(e.Causes, ac.Cause) {
			return fmt.Errorf("%s의 원인 후보가 아닌 %s", e.FaultType, ac.Cause)
		}
		if seen[ac.Cause] {
			return fmt.Errorf("원인 %s 중복", ac.Cause)
		}
		seen[ac.Cause] = true
	}
	for _, ca := range e.Causes {
		if !seen[ca] {
			return fmt.Errorf("원인 후보 %s 빠짐", ca)
		}
	}
	if !slices.Contains(e.Actions, ans.Action) {
		return fmt.Errorf("%s의 권고 조치가 아닌 %s", e.FaultType, ans.Action)
	}
	return nil
}

// scopeIndex is the index of a fault type's entry in scope, or -1.
func scopeIndex(scope []ScopeEntry, ft FaultType) int {
	return slices.IndexFunc(scope, func(e ScopeEntry) bool { return e.FaultType == ft })
}
