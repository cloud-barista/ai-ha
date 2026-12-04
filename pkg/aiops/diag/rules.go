package diag

// rule confirms a fault from a single condition the framework recorded. It
// decides at once, costs nothing and gives the same result for the same input.
type rule struct {
	fault FaultType
	// code is the condition that confirms the fault.
	code string
	// support are evidence items cited with it, when present.
	support []string
}

// rules are tried in order; the first whose condition is present confirms.
var rules = []rule{
	// Both nodes Primary is the one condition that cannot wait for anything
	// else to be read: an operator has to look first.
	{fault: FaultSplitBrain, code: "both_primary", support: []string{
		"primary.drbd.role", "standby.drbd.role", "primary.drbd.conn", "standby.drbd.conn",
	}},
}

// applyRules returns the fault a rule confirms and the evidence it rests on.
func applyRules(c *Context) (FaultType, []EvidenceRef, bool) {
	for _, r := range rules {
		if !c.has(r.code) {
			continue
		}
		refs := c.citeReason(r.code)
		refs = append(refs, c.cite(r.support...)...)
		return r.fault, refs, true
	}
	return "", nil, false
}

// condition is one signal a correlation entry needs. Desc names it for the
// operator when it is missing.
type condition struct {
	desc  string
	holds func(*Context) bool
}

// correlation confirms a fault from a combination of signals (layer 2): a
// decision table, so it confirms only the combinations it lists.
type correlation struct {
	fault FaultType
	// trigger is the condition code that puts the entry in question. An entry
	// whose trigger is present but whose other conditions do not all hold is
	// a near miss, reported to say why the incident was not confirmed.
	trigger    string
	conditions []condition
	// cite are the evidence items the confirmation rests on, after the
	// trigger's.
	cite []string
}

var (
	standbyFresh = condition{"대기 노드 보고 최신", func(c *Context) bool { return c.fresh(roleStandby) }}
	primaryFresh = condition{"운영 노드 보고 최신", func(c *Context) bool { return c.fresh(rolePrimary) }}
	linkDown     = condition{"복제 단절 (link_down*)", func(c *Context) bool {
		return c.has("link_down") || c.has("link_down_persistent")
	}}
	linkNotDown = condition{"복제 단절 없음", func(c *Context) bool { return !linkDown.holds(c) }}
)

// valueIs is the condition that an evidence item has a value.
func valueIs(desc, id, want string) condition {
	return condition{desc, func(c *Context) bool { return c.value(id) == want }}
}

// correlations is the decision table. A silent primary has three causes: its
// instance stopped, its path to the framework broke, or its agent stopped. Only
// the first is a reason to fail over, and the standby's replication link tells
// them apart: DRBD keeps it up for as long as the primary's kernel runs and the
// two can reach each other.
var correlations = []correlation{
	{
		fault:   FaultPrimaryNodeDown,
		trigger: "primary_report_lost",
		conditions: []condition{
			standbyFresh,
			linkDown,
			valueIs("대기가 본 상대 역할 Unknown", "standby.drbd.peer_role", "Unknown"),
		},
		cite: []string{"reason.link_down", "reason.link_down_persistent", "primary.report_age_s",
			"standby.report_age_s", "standby.drbd.conn", "standby.drbd.peer_role", "standby.drbd.peer_disk"},
	},
	{
		fault:   FaultMgmtLinkLost,
		trigger: "primary_report_lost",
		conditions: []condition{
			standbyFresh,
			linkNotDown,
			valueIs("대기의 복제 연결 Connected", "standby.drbd.conn", "Connected"),
			valueIs("대기가 본 상대 역할 Primary", "standby.drbd.peer_role", "Primary"),
		},
		cite: []string{"primary.report_age_s", "standby.report_age_s", "standby.drbd.conn",
			"standby.drbd.peer_role", "standby.drbd.peer_disk"},
	},
	{
		fault:      FaultPrimaryServiceStopped,
		trigger:    "primary_service_down",
		conditions: []condition{primaryFresh},
		cite:       []string{"primary.service", "primary.port", "primary.report_age_s"},
	},
}

// NearMiss is a correlation entry whose trigger was present but not all of
// whose conditions held: why the layer did not confirm that fault.
type NearMiss struct {
	FaultType FaultType `json:"faultType"`
	Matched   []string  `json:"matched"`
	Missing   []string  `json:"missing"`
}

// applyCorrelations returns the fault an entry confirms and the evidence it
// rests on, or the near misses when none confirms.
func applyCorrelations(c *Context) (FaultType, []EvidenceRef, []NearMiss, bool) {
	var misses []NearMiss
	for _, k := range correlations {
		if !c.has(k.trigger) {
			continue
		}
		miss := NearMiss{FaultType: k.fault, Matched: []string{k.trigger}}
		for _, cond := range k.conditions {
			if cond.holds(c) {
				miss.Matched = append(miss.Matched, cond.desc)
			} else {
				miss.Missing = append(miss.Missing, cond.desc)
			}
		}
		if len(miss.Missing) == 0 {
			refs := c.citeReason(k.trigger)
			refs = append(refs, c.cite(k.cite...)...)
			return k.fault, refs, nil, true
		}
		misses = append(misses, miss)
	}
	return "", nil, misses, false
}
