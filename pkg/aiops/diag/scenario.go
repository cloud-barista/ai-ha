// Package diag is the HA support agent's diagnosis: it turns an HA group's
// state into an incident with its evidence, and confirms the fault in layers —
// rules, then correlation, then AI inference — stopping at the first layer that
// confirms it.
//
// It depends on the framework only through the northbound contract
// (pkg/api/rest/model), never on the framework's packages: the agent reaches
// the framework through its northbound interface alone.
package diag

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
)

// Scenario is an HA group's state at one moment, in the shape the northbound
// API answers it (GET /aiha/ha/groups/{groupId} and GET /aiha/ha/events), so
// that reading it from the API instead of a file changes only the input.
type Scenario struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// At is the moment the state is read: the clock report ages and
	// staleness are judged against.
	At     time.Time       `json:"at"`
	Group  Group           `json:"group"`
	Events []model.HAEvent `json:"events,omitempty"`
	// Observations are values today's health reports do not carry. They exist
	// for the prototype alone and are marked as such wherever they are shown.
	Observations []Observation `json:"observations,omitempty"`
}

// Group is model.HAGroupInfo with its reasons as the framework records them.
// The northbound contract carries reasons as messages only, which leaves the
// condition codes the diagnosis reads out; this field shadows that one until
// the contract carries them.
type Group struct {
	model.HAGroupInfo
	Reasons []Reason `json:"reasons,omitempty"`
}

// Reason is one condition behind a group's verdict, as the framework's health
// evaluation records it.
type Reason struct {
	// Code identifies the condition, such as both_primary.
	Code string `json:"code"`
	// Severity is attention or error.
	Severity string `json:"severity"`
	// Node is primary or standby, empty for the pair.
	Node    string `json:"node,omitempty"`
	Message string `json:"message,omitempty"`
}

// Observation is a value the prototype is given beyond the health reports,
// such as a node's GPU memory use.
type Observation struct {
	// ID names the value as evidence, starting with the node it is about.
	ID          string    `json:"id"`
	Value       string    `json:"value"`
	CollectedAt time.Time `json:"collectedAt"`
}

var (
	reasonCode    = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	observationID = regexp.MustCompile(`^(primary|standby)\.[a-z0-9_]+(\.[a-z0-9_]+)*$`)
)

// LoadScenario reads a scenario file. A field it does not know is refused: a
// misspelled field would otherwise drop out of the diagnosis unnoticed.
func LoadScenario(path string) (*Scenario, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read scenario: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var sc Scenario
	if err := dec.Decode(&sc); err != nil {
		return nil, fmt.Errorf("failed to parse scenario %s: %w", path, err)
	}
	if err := sc.validate(); err != nil {
		return nil, fmt.Errorf("scenario %s: %w", path, err)
	}
	return &sc, nil
}

func (sc *Scenario) validate() error {
	var errs []error
	if sc.Name == "" {
		errs = append(errs, errors.New("name is required"))
	}
	if sc.At.IsZero() {
		errs = append(errs, errors.New("at is required"))
	}
	if sc.Group.GroupID == "" {
		errs = append(errs, errors.New("group.groupId is required"))
	}
	if sc.Group.Primary.Role != rolePrimary {
		errs = append(errs, fmt.Errorf("group.primary.role must be primary, not %q", sc.Group.Primary.Role))
	}
	if sc.Group.Standby.Role != roleStandby {
		errs = append(errs, fmt.Errorf("group.standby.role must be standby, not %q", sc.Group.Standby.Role))
	}
	switch sc.Group.Verdict {
	case "ok", "attention", "error":
	default:
		errs = append(errs, fmt.Errorf("group.verdict must be ok, attention or error, not %q", sc.Group.Verdict))
	}
	// The framework derives the verdict from its reasons: ok exactly when it
	// recorded none.
	if (sc.Group.Verdict == "ok") != (len(sc.Group.Reasons) == 0) {
		errs = append(errs, fmt.Errorf("group.verdict %q does not fit %d reason(s): ok means none were recorded",
			sc.Group.Verdict, len(sc.Group.Reasons)))
	}
	for i, r := range sc.Group.Reasons {
		if !reasonCode.MatchString(r.Code) {
			errs = append(errs, fmt.Errorf("group.reasons[%d].code %q is not a condition code", i, r.Code))
		}
		if r.Severity != "attention" && r.Severity != "error" {
			errs = append(errs, fmt.Errorf("group.reasons[%d].severity must be attention or error, not %q", i, r.Severity))
		}
		if r.Node != "" && r.Node != rolePrimary && r.Node != roleStandby {
			errs = append(errs, fmt.Errorf("group.reasons[%d].node must be primary, standby or empty, not %q", i, r.Node))
		}
	}
	for i, o := range sc.Observations {
		if !observationID.MatchString(o.ID) {
			errs = append(errs, fmt.Errorf("observations[%d].id %q must name a node first, as in primary.gpu.memory_used_pct", i, o.ID))
		}
		if o.Value == "" {
			errs = append(errs, fmt.Errorf("observations[%d].value is required", i))
		}
		if o.CollectedAt.IsZero() {
			errs = append(errs, fmt.Errorf("observations[%d].collectedAt is required", i))
		}
	}
	return errors.Join(errs...)
}
