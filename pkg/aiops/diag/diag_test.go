package diag

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
)

var at = time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)

func ago(d time.Duration) *time.Time {
	t := at.Add(-d)
	return &t
}

// scenario is a protected group whose nodes both reported 10 seconds ago,
// with the given verdict and reasons.
func scenario(verdict string, reasons ...Reason) *Scenario {
	zero := int64(0)
	return &Scenario{
		Name: "test",
		At:   at,
		Group: Group{
			HAGroupInfo: model.HAGroupInfo{
				GroupID: "g1", Name: "inference-ha", State: "protected", Verdict: verdict,
				Primary: model.HANodeStatus{
					SystemID: "sys-primary", Role: "primary", Disk: "/dev/disk/by-id/nvme-vol0123",
					ReportedAt: ago(10 * time.Second), ServiceUp: true, PortOpen: true,
					HealthCode: 200, LatencyMs: 30, GPUsSeen: 1,
					Replication: &model.HAReplicationStatus{Role: "Primary", PeerRole: "Secondary",
						Connection: "Connected", Disk: "UpToDate", PeerDisk: "UpToDate", OutOfSyncBytes: &zero},
				},
				Standby: model.HANodeStatus{
					SystemID: "sys-standby", Role: "standby", Disk: "/dev/disk/by-id/nvme-vol0456",
					ReportedAt: ago(10 * time.Second), GPUsSeen: 1,
					Replication: &model.HAReplicationStatus{Role: "Secondary", PeerRole: "Primary",
						Connection: "Connected", Disk: "UpToDate", PeerDisk: "UpToDate", OutOfSyncBytes: &zero},
				},
				Resource:       model.HAResourceSpec{Name: "aiha-r0", Device: "/dev/drbd0", MountPoint: "/data", Port: 7789},
				Service:        model.HAServiceSpec{Unit: "ai-service.service", Port: 8000, HealthPath: "/healthz", ExpectedGPUs: 1},
				ServiceAddress: "10.0.1.20:8000",
			},
			Reasons: reasons,
		},
	}
}

var healthFailed = Reason{Code: "primary_health_failed", Severity: "error", Node: "primary"}

func mustContext(t *testing.T, sc *Scenario) *Context {
	t.Helper()
	c, err := NewContext(sc)
	if err != nil {
		t.Fatalf("context: %v", err)
	}
	return c
}

// diagnose diagnoses a scenario with the AI inference layer off.
func diagnose(t *testing.T, sc *Scenario) Diagnosis {
	t.Helper()
	d, err := Diagnose(context.Background(), mustContext(t, sc), nil)
	if err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	return d
}

func TestLoadScenarioRefusesUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	data := `{"name":"x","at":"2026-12-02T03:00:00Z","group":{"groupId":"g","verdict":"error",` +
		`"primary":{"role":"primary"},"standby":{"role":"standby"},"reasonz":[]}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := LoadScenario(path); err == nil || !strings.Contains(err.Error(), "reasonz") {
		t.Fatalf("err = %v, want the unknown field named", err)
	}
}

func TestScenarioValidation(t *testing.T) {
	cases := map[string]func(*Scenario){
		"no name":         func(sc *Scenario) { sc.Name = "" },
		"no time":         func(sc *Scenario) { sc.At = time.Time{} },
		"no group":        func(sc *Scenario) { sc.Group.GroupID = "" },
		"verdict":         func(sc *Scenario) { sc.Group.Verdict = "bad" },
		"primary role":    func(sc *Scenario) { sc.Group.Primary.Role = "standby" },
		"reason code":     func(sc *Scenario) { sc.Group.Reasons = []Reason{{Code: "Both Primary", Severity: "error"}} },
		"reason severity": func(sc *Scenario) { sc.Group.Reasons = []Reason{{Code: "both_primary", Severity: "ok"}} },
		"reason node": func(sc *Scenario) {
			sc.Group.Reasons = []Reason{{Code: "gpu_missing", Severity: "attention", Node: "witness"}}
		},
		"observation id":        func(sc *Scenario) { sc.Observations = []Observation{{ID: "gpu.memory", Value: "1", CollectedAt: at}} },
		"observation value":     func(sc *Scenario) { sc.Observations = []Observation{{ID: "primary.gpu.memory", CollectedAt: at}} },
		"observation collected": func(sc *Scenario) { sc.Observations = []Observation{{ID: "primary.gpu.memory", Value: "1"}} },
		"ok with a reason":      func(sc *Scenario) { sc.Group.Verdict = "ok" },
		"error without reasons": func(sc *Scenario) { sc.Group.Reasons = nil },
	}
	for _, sc := range []*Scenario{scenario("ok"), scenario("error", healthFailed)} {
		if err := sc.validate(); err != nil {
			t.Fatalf("valid scenario refused: %v", err)
		}
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			sc := scenario("error", healthFailed)
			spoil(sc)
			if err := sc.validate(); err == nil {
				t.Fatal("validated, want an error")
			}
		})
	}
}

func TestContextEvidence(t *testing.T) {
	sc := scenario("error",
		Reason{Code: "primary_report_lost", Severity: "error", Node: "primary"},
		Reason{Code: "link_down", Severity: "attention"},
	)
	sc.Group.Primary.ReportedAt = ago(3 * time.Minute)
	sc.Observations = []Observation{{ID: "primary.gpu.memory_used_pct", Value: "98", CollectedAt: *ago(5 * time.Second)}}
	c := mustContext(t, sc)

	want := map[string]string{
		"group.verdict":                      "error",
		"reason.primary_report_lost.primary": "error",
		"reason.link_down":                   "attention",
		"primary.report_age_s":               "180",
		"primary.health.code":                "200",
		"primary.drbd.conn":                  "Connected",
		"standby.service":                    "inactive",
		"standby.drbd.peer_role":             "Primary",
		"primary.gpu.memory_used_pct":        "98",
	}
	for id, value := range want {
		e, ok := c.Lookup(id)
		if !ok {
			t.Errorf("%s missing", id)
			continue
		}
		if e.Value != value {
			t.Errorf("%s = %q, want %q", id, e.Value, value)
		}
	}
	if _, ok := c.Lookup("standby.health.code"); ok {
		t.Error("standby.health.code present though the standby reported no health code")
	}

	// A silent node's values are what it said before, not what it does now.
	// The report's age is measured now, so it is not stale itself.
	if e, _ := c.Lookup("primary.service"); !e.Stale {
		t.Error("primary.service not marked stale for a report 3 minutes old")
	}
	if e, _ := c.Lookup("primary.report_age_s"); e.Stale {
		t.Error("primary.report_age_s marked stale")
	}
	if c.fresh(rolePrimary) || !c.fresh(roleStandby) {
		t.Errorf("fresh: primary %v, standby %v", c.fresh(rolePrimary), c.fresh(roleStandby))
	}
	if e, _ := c.Lookup("standby.service"); e.Stale {
		t.Error("standby.service marked stale for a report 10 seconds old")
	}
	if e, _ := c.Lookup("primary.gpu.memory_used_pct"); e.Source != SourceObservation {
		t.Errorf("observation source = %q", e.Source)
	}

	if c.Incident.Signature != "link_down+primary_report_lost" {
		t.Errorf("signature = %q", c.Incident.Signature)
	}
}

// The context is what the AI inference layer will send to a model, so it must
// not carry the group's addresses, disks or system IDs.
func TestContextCarriesNoAddresses(t *testing.T) {
	c := mustContext(t, scenario("error", Reason{Code: "primary_health_failed", Severity: "error", Node: "primary"}))
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	for _, secret := range []string{"10.0.1.20", "/dev/disk/by-id", "/dev/drbd0", "sys-primary", "sys-standby"} {
		if strings.Contains(s, secret) {
			t.Errorf("context carries %q", secret)
		}
	}
	if ip := regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b`).FindString(s); ip != "" {
		t.Errorf("context carries an IPv4 address %q", ip)
	}
}

func TestEvidenceGivenTwiceIsRefused(t *testing.T) {
	sc := scenario("error", Reason{Code: "primary_health_failed", Severity: "error", Node: "primary"})
	sc.Observations = []Observation{{ID: "primary.health.code", Value: "500", CollectedAt: at}}
	if _, err := NewContext(sc); err == nil {
		t.Fatal("built a context in which primary.health.code has two values")
	}
}

// The same symptoms in the same group at the same time make the same incident.
func TestIncidentIDIsStable(t *testing.T) {
	r := Reason{Code: "primary_health_failed", Severity: "error", Node: "primary"}
	a, b := mustContext(t, scenario("error", r)), mustContext(t, scenario("error", r))
	if a.Incident.ID != b.Incident.ID || !strings.HasPrefix(a.Incident.ID, "inc-") {
		t.Errorf("IDs %q and %q", a.Incident.ID, b.Incident.ID)
	}
	c := mustContext(t, scenario("error", Reason{Code: "link_down", Severity: "attention"}))
	if c.Incident.ID == a.Incident.ID {
		t.Error("different symptoms share an incident ID")
	}
}

func TestHealthy(t *testing.T) {
	if !mustContext(t, scenario("ok")).Healthy() {
		t.Error("ok with no reasons is not healthy")
	}
	if mustContext(t, scenario("attention", Reason{Code: "resyncing", Severity: "attention"})).Healthy() {
		t.Error("a recorded condition is healthy")
	}
}

func TestRuleConfirmsSplitBrain(t *testing.T) {
	sc := scenario("error",
		Reason{Code: "both_primary", Severity: "error"},
		Reason{Code: "link_down_persistent", Severity: "error"},
	)
	sc.Group.Standby.Replication.Role = "Primary"
	d := diagnose(t, sc)

	if d.Layer != LayerRule || d.FaultType != FaultSplitBrain || d.Severity != SeverityCritical ||
		d.Action != ActionInvestigate || d.LLMCalls != 0 {
		t.Fatalf("diagnosis = %+v", d)
	}
	if d.AIIncomplete != "" || d.Undetermined != "" {
		t.Errorf("confirmed diagnosis says AIIncomplete %q, Undetermined %q", d.AIIncomplete, d.Undetermined)
	}
	if len(d.Evidence) == 0 || d.Evidence[0] != (EvidenceRef{ID: "reason.both_primary", Value: "error"}) {
		t.Errorf("evidence = %v, want the condition first", d.Evidence)
	}
	for _, ref := range d.Evidence[1:] {
		if ref.ID == "standby.drbd.role" && ref.Value != "Primary" {
			t.Errorf("standby.drbd.role cited as %q", ref.Value)
		}
	}
}

// An incident no layer confirms waits for AI inference, its severity taken
// from the framework's verdict meanwhile.
func TestUnconfirmedIncident(t *testing.T) {
	d := diagnose(t, scenario("error", healthFailed))
	if d.Layer != "" || d.FaultType != "" || d.Action != "" || d.Undetermined == "" ||
		d.AIIncomplete != AIDisabled || len(d.NearMisses) != 0 {
		t.Fatalf("diagnosis = %+v", d)
	}
	if d.Severity != SeverityWarning {
		t.Errorf("severity = %s, want warning for an error verdict", d.Severity)
	}
	d = diagnose(t, scenario("attention", Reason{Code: "primary_health_slow", Severity: "attention", Node: "primary"}))
	if d.Severity != SeverityCaution {
		t.Errorf("severity = %s, want caution for an attention verdict", d.Severity)
	}
}

// primaryDown is a group whose primary fell silent three minutes ago while
// the standby lost its replication peer.
func primaryDown() *Scenario {
	sc := scenario("error",
		Reason{Code: "primary_report_lost", Severity: "error", Node: "primary"},
		Reason{Code: "link_down_persistent", Severity: "error"},
	)
	sc.Group.State = "failover_pending"
	sc.Group.Primary.ReportedAt = ago(3 * time.Minute)
	r := sc.Group.Standby.Replication
	r.Connection, r.PeerRole, r.PeerDisk, r.OutOfSyncBytes = "Connecting", "Unknown", "DUnknown", nil
	return sc
}

func preconditionStatus(d Diagnosis) map[string]PreconditionStatus {
	m := map[string]PreconditionStatus{}
	for _, p := range d.Preconditions {
		m[p.Code] = p.Status
	}
	return m
}

func TestCorrelationConfirmsPrimaryNodeDown(t *testing.T) {
	d := diagnose(t, primaryDown())
	if d.Layer != LayerCorrelation || d.FaultType != FaultPrimaryNodeDown || d.Severity != SeverityCritical ||
		d.Action != ActionFailover || d.HeldAction != "" || !d.ApprovalRequired {
		t.Fatalf("diagnosis = %+v", d)
	}
	want := map[string]PreconditionStatus{
		PreFailoverPending:    PreconditionMet,
		PreStandbyReady:       PreconditionMet,
		PrePrimaryFenced:      PreconditionUnverifiable,
		PreStandbyDataCurrent: PreconditionUnverifiable,
	}
	if got := preconditionStatus(d); len(got) != len(want) {
		t.Errorf("preconditions = %v", got)
	} else {
		for code, status := range want {
			if got[code] != status {
				t.Errorf("%s = %s, want %s", code, got[code], status)
			}
		}
	}
	if d.Evidence[0].ID != "reason.primary_report_lost.primary" {
		t.Errorf("evidence starts with %s, want the trigger", d.Evidence[0].ID)
	}
}

// The same silence with the standby still replicating with the primary is
// not a reason to fail over: the primary runs.
func TestCorrelationConfirmsMgmtLinkLost(t *testing.T) {
	sc := scenario("error", Reason{Code: "primary_report_lost", Severity: "error", Node: "primary"})
	sc.Group.State = "failover_pending"
	sc.Group.Primary.ReportedAt = ago(3 * time.Minute)
	d := diagnose(t, sc)
	if d.Layer != LayerCorrelation || d.FaultType != FaultMgmtLinkLost || d.Severity != SeverityWarning ||
		d.Action != ActionInvestigate || d.ApprovalRequired || len(d.Preconditions) != 0 {
		t.Fatalf("diagnosis = %+v", d)
	}
}

func TestCorrelationConfirmsServiceStopped(t *testing.T) {
	sc := scenario("error", Reason{Code: "primary_service_down", Severity: "error", Node: "primary"})
	sc.Group.Primary.ServiceUp = false
	d := diagnose(t, sc)
	if d.Layer != LayerCorrelation || d.FaultType != FaultPrimaryServiceStopped ||
		d.Action != ActionRestartService || !d.ApprovalRequired {
		t.Fatalf("diagnosis = %+v", d)
	}
	got := preconditionStatus(d)
	if got[PrePrimaryReportFresh] != PreconditionMet || got[PreRestartsWithinLimit] != PreconditionUnverifiable {
		t.Errorf("preconditions = %v", got)
	}
}

// When both nodes are silent neither entry holds. The incident says which
// entries came close and what they lacked, and is not sent to the model: a
// silent primary is no service-level fault for it to rank causes of.
func TestNearMissesWhenBothNodesAreSilent(t *testing.T) {
	sc := primaryDown()
	sc.Group.Standby.ReportedAt = ago(3 * time.Minute)
	d := diagnose(t, sc)
	if d.Layer != "" || d.AIIncomplete != AIOutOfScope {
		t.Fatalf("diagnosis = %+v", d)
	}
	if len(d.NearMisses) != 2 {
		t.Fatalf("near misses = %+v, want both silent-primary entries", d.NearMisses)
	}
	for _, m := range d.NearMisses {
		if !slices.Contains(m.Missing, standbyFresh.desc) {
			t.Errorf("%s: missing = %v, want %q among them", m.FaultType, m.Missing, standbyFresh.desc)
		}
		if m.Matched[0] != "primary_report_lost" {
			t.Errorf("%s: matched = %v, want the trigger first", m.FaultType, m.Matched)
		}
	}
}

// An unmet precondition holds the action back: the agent recommends
// investigation and asks no approval.
func TestUnmetPreconditionHoldsTheAction(t *testing.T) {
	cases := map[string]struct {
		spoil func(*Scenario)
		code  string
	}{
		"not failover_pending": {func(sc *Scenario) { sc.Group.State = "degraded" }, PreFailoverPending},
		"standby disk":         {func(sc *Scenario) { sc.Group.Standby.Replication.Disk = "Outdated" }, PreStandbyReady},
		"standby GPU":          {func(sc *Scenario) { sc.Group.Standby.GPUsSeen = 0 }, PreStandbyReady},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sc := primaryDown()
			tc.spoil(sc)
			d := diagnose(t, sc)
			if d.FaultType != FaultPrimaryNodeDown || d.Action != ActionInvestigate ||
				d.HeldAction != ActionFailover || d.ApprovalRequired {
				t.Fatalf("diagnosis = %+v", d)
			}
			for _, p := range d.Preconditions {
				if p.Code == tc.code && (p.Status != PreconditionUnmet || p.Detail == "") {
					t.Errorf("%s = %+v, want unmet with a detail", tc.code, p)
				}
			}
		})
	}
}

// Every fault type a layer confirms has a severity and an action.
func TestFaultsAreDefined(t *testing.T) {
	var types []FaultType
	for _, r := range rules {
		types = append(types, r.fault)
	}
	for _, k := range correlations {
		types = append(types, k.fault)
	}
	for _, e := range aiScope {
		types = append(types, e.FaultType)
	}
	for _, ft := range types {
		f, ok := faults[ft]
		if !ok || f.severity == "" || f.action == "" {
			t.Errorf("fault %s has no severity or action", ft)
		}
	}
}
