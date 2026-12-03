package diag

import "slices"

// Cause is a candidate cause of a fault.
type Cause string

// Causes the AI inference layer ranks.
const (
	CauseModelLoadFailed       Cause = "model_load_failed"
	CauseDeviceMemoryExhausted Cause = "device_memory_exhausted"
	CauseOverload              Cause = "overload"
	CauseAbnormalExit          Cause = "abnormal_exit"
	CauseOutOfMemory           Cause = "out_of_memory"
	CauseMisconfiguration      Cause = "misconfiguration"
)

// ScopeEntry is a fault type the AI inference layer may name, with the causes
// it ranks and the actions it may recommend.
type ScopeEntry struct {
	FaultType FaultType `json:"faultType"`
	Causes    []Cause   `json:"causes"`
	Actions   []Action  `json:"actions"`
	// Checks are what tells the causes apart.
	Checks string `json:"checks"`

	// triggers are the framework conditions that bring the fault type into an
	// incident's scope.
	triggers []string
}

// aiScope is the cause scope. The prototype gives the AI inference layer the
// service-level fault types only. The node and replication faults that lead to
// a failover are left to the rule and correlation layers, whose results can be
// reproduced; an incident with none of these triggers is not sent to the model.
var aiScope = []ScopeEntry{
	{
		FaultType: FaultAPIDegraded,
		Causes:    []Cause{CauseModelLoadFailed, CauseDeviceMemoryExhausted, CauseOverload},
		Actions:   []Action{ActionObserve, ActionInvestigate},
		Checks:    "HTTP status code of the health API, its latency, device memory use, how long the service has run",
		triggers:  []string{"primary_health_failed", "primary_health_slow", "probe_health_failed"},
	},
	{
		FaultType: FaultPrimaryServiceStopped,
		Causes:    []Cause{CauseAbnormalExit, CauseOutOfMemory, CauseMisconfiguration},
		Actions:   []Action{ActionRestartService, ActionInvestigate},
		Checks:    "service unit state, why it exited, how often it restarted",
		triggers:  []string{"primary_service_down", "primary_port_closed"},
	},
}

// scopeFor returns the entries an incident's conditions bring into scope.
func scopeFor(c *Context) []ScopeEntry {
	var scope []ScopeEntry
	for _, e := range aiScope {
		if slices.ContainsFunc(e.triggers, c.has) {
			scope = append(scope, e)
		}
	}
	return scope
}
