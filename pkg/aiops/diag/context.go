package diag

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
)

const (
	rolePrimary = "primary"
	roleStandby = "standby"
)

// staleAfter is how old a report may be before its values stop describing the
// node's present state. It matches the framework's default for judging a node
// silent (AIHA_FRAMEWORK_HA_STALE_AFTER), so that a value is called stale when
// the framework would call its node silent.
const staleAfter = 90 * time.Second

// Evidence sources.
const (
	SourceGroup       = "group"
	SourceReason      = "reason"
	SourceReport      = "report"
	SourceObservation = "observation"
)

// Evidence is one fact a diagnosis may cite. Its ID is stable and names what
// it is (primary.health.code), so that a cited fact can be checked against the
// input it came from.
type Evidence struct {
	ID    string `json:"id"`
	Value string `json:"value"`
	// Source is where the fact came from: group, reason, report, or
	// observation (prototype-only input).
	Source      string     `json:"source"`
	CollectedAt *time.Time `json:"collectedAt,omitempty"`
	// Stale marks a value older than staleAfter: what the node said before it
	// fell silent, not what it is doing now.
	Stale bool `json:"stale,omitempty"`
}

// EvidenceRef cites one evidence item with the value it was cited for.
type EvidenceRef struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

// Event is a group event as an incident lists it: what changed and when, not
// the message.
type Event struct {
	Seq  int64     `json:"seq"`
	Kind string    `json:"kind"`
	From string    `json:"from,omitempty"`
	To   string    `json:"to,omitempty"`
	At   time.Time `json:"at"`
}

// Incident is the unit diagnosis, alarm and record are about.
type Incident struct {
	ID        string `json:"id"`
	GroupID   string `json:"groupId"`
	GroupName string `json:"groupName"`
	// DetectedAt is the earliest event's time, or the scenario's when it has
	// none.
	DetectedAt time.Time `json:"detectedAt"`
	// Signature is the incident's condition codes, sorted and joined by "+":
	// the same symptoms give the same signature.
	Signature string  `json:"signature"`
	Events    []Event `json:"events,omitempty"`
}

// Target is what the group protects, as far as diagnosis needs it. Addresses,
// disks and system IDs are left out: they help no diagnosis and are the
// network configuration the context must not carry.
type Target struct {
	ServiceUnit        string `json:"serviceUnit"`
	ServicePort        int    `json:"servicePort"`
	HealthPath         string `json:"healthPath,omitempty"`
	ExpectedGPUs       int    `json:"expectedGpus,omitempty"`
	MaxHealthLatencyMs int    `json:"maxHealthLatencyMs,omitempty"`
}

// Context is what the layers diagnose from: the incident, the target and the
// evidence.
type Context struct {
	Incident Incident   `json:"incident"`
	Target   Target     `json:"target"`
	Evidence []Evidence `json:"evidence"`

	verdict string
	codes   map[string]bool
	byID    map[string]Evidence
}

// NewContext builds a scenario's diagnosis context.
func NewContext(sc *Scenario) (*Context, error) {
	g := sc.Group
	c := &Context{
		Target: Target{
			ServiceUnit:        g.Service.Unit,
			ServicePort:        g.Service.Port,
			HealthPath:         g.Service.HealthPath,
			ExpectedGPUs:       g.Service.ExpectedGPUs,
			MaxHealthLatencyMs: g.Service.MaxHealthLatencyMs,
		},
		verdict: g.Verdict,
		codes:   map[string]bool{},
		byID:    map[string]Evidence{},
	}

	add := func(e Evidence) error {
		if _, dup := c.byID[e.ID]; dup {
			return fmt.Errorf("evidence %s is given twice", e.ID)
		}
		c.byID[e.ID] = e
		c.Evidence = append(c.Evidence, e)
		return nil
	}

	for _, e := range []Evidence{
		{ID: "group.state", Value: g.State, Source: SourceGroup},
		{ID: "group.verdict", Value: g.Verdict, Source: SourceGroup},
	} {
		if err := add(e); err != nil {
			return nil, err
		}
	}
	for _, r := range g.Reasons {
		c.codes[r.Code] = true
		id := "reason." + r.Code
		if r.Node != "" {
			id += "." + r.Node
		}
		if err := add(Evidence{ID: id, Value: r.Severity, Source: SourceReason}); err != nil {
			return nil, err
		}
	}
	for _, n := range []model.HANodeStatus{g.Primary, g.Standby} {
		for _, e := range nodeEvidence(n, g.Service.ExpectedGPUs, sc.At) {
			if err := add(e); err != nil {
				return nil, err
			}
		}
	}
	for _, o := range sc.Observations {
		collected := o.CollectedAt
		e := Evidence{ID: o.ID, Value: o.Value, Source: SourceObservation,
			CollectedAt: &collected, Stale: sc.At.Sub(collected) > staleAfter}
		if err := add(e); err != nil {
			return nil, err
		}
	}

	codes := make([]string, 0, len(c.codes))
	for code := range c.codes {
		codes = append(codes, code)
	}
	slices.Sort(codes)
	signature := strings.Join(codes, "+")

	detected := sc.At
	events := make([]Event, 0, len(sc.Events))
	for _, e := range sc.Events {
		events = append(events, Event{Seq: e.Seq, Kind: e.Kind, From: e.From, To: e.To, At: e.At})
		if e.At.Before(detected) {
			detected = e.At
		}
	}

	sum := sha256.Sum256([]byte(g.GroupID + "|" + signature + "|" + detected.UTC().Format(time.RFC3339)))
	c.Incident = Incident{
		ID:         "inc-" + hex.EncodeToString(sum[:4]),
		GroupID:    g.GroupID,
		GroupName:  g.Name,
		DetectedAt: detected,
		Signature:  signature,
		Events:     events,
	}
	return c, nil
}

// nodeEvidence is what a node's latest report says, each value stamped with
// the report's time.
func nodeEvidence(n model.HANodeStatus, expectedGPUs int, at time.Time) []Evidence {
	role := n.Role
	if n.ReportedAt == nil {
		return []Evidence{{ID: role + ".report", Value: "none", Source: SourceReport}}
	}
	reported := *n.ReportedAt
	stale := at.Sub(reported) > staleAfter
	var out []Evidence
	put := func(item, value string) {
		out = append(out, Evidence{ID: role + "." + item, Value: value, Source: SourceReport,
			CollectedAt: &reported, Stale: stale})
	}

	// The report's age is measured now, so it is never stale itself; it is
	// what says whether the values below are.
	out = append(out, Evidence{ID: role + ".report_age_s", Source: SourceReport,
		Value: strconv.FormatInt(int64(at.Sub(reported)/time.Second), 10)})
	put("service", pick(n.ServiceUp, "active", "inactive"))
	put("port", pick(n.PortOpen, "open", "closed"))
	if n.HealthCode != 0 {
		put("health.code", strconv.Itoa(n.HealthCode))
		put("health.latency_ms", strconv.FormatInt(n.LatencyMs, 10))
	}
	if expectedGPUs > 0 || n.GPUsSeen > 0 {
		put("gpu.count", strconv.Itoa(n.GPUsSeen))
	}
	if r := n.Replication; r != nil {
		switch {
		case r.Error != "":
			put("drbd.status", "unreadable")
		case r.ResourceAbsent:
			put("drbd.status", "absent")
		default:
			put("drbd.role", r.Role)
			put("drbd.peer_role", r.PeerRole)
			put("drbd.conn", r.Connection)
			put("drbd.disk", r.Disk)
			put("drbd.peer_disk", r.PeerDisk)
			if r.OutOfSyncBytes != nil {
				put("drbd.out_of_sync_bytes", strconv.FormatInt(*r.OutOfSyncBytes, 10))
			}
		}
	}
	return out
}

func pick(b bool, yes, no string) string {
	if b {
		return yes
	}
	return no
}

// Healthy reports whether there is nothing to diagnose: the framework judged
// the group ok and recorded no condition.
func (c *Context) Healthy() bool {
	return c.verdict == "ok" && len(c.codes) == 0
}

// has reports whether the framework recorded a condition.
func (c *Context) has(code string) bool { return c.codes[code] }

// value returns an evidence item's value, empty when there is no such item.
func (c *Context) value(id string) string { return c.byID[id].Value }

// fresh reports whether a node's latest report is recent enough to describe
// what it is doing now.
func (c *Context) fresh(role string) bool {
	age, err := strconv.Atoi(c.value(role + ".report_age_s"))
	return err == nil && time.Duration(age)*time.Second <= staleAfter
}

// cite returns references to the evidence items that exist among ids, in that
// order.
func (c *Context) cite(ids ...string) []EvidenceRef {
	var refs []EvidenceRef
	for _, id := range ids {
		if e, ok := c.byID[id]; ok {
			refs = append(refs, EvidenceRef{ID: e.ID, Value: e.Value})
		}
	}
	return refs
}

// citeReason returns references to a condition's evidence, for the pair and
// for each node it was recorded on.
func (c *Context) citeReason(code string) []EvidenceRef {
	id := "reason." + code
	return c.cite(id, id+"."+rolePrimary, id+"."+roleStandby)
}

// Lookup returns an evidence item by its ID.
func (c *Context) Lookup(id string) (Evidence, bool) {
	e, ok := c.byID[id]
	return e, ok
}
