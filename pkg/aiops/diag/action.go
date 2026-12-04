package diag

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Severity is an alarm's severity, by its effect on the service.
type Severity string

// Severities, most severe first.
const (
	// SeverityCritical: the service is down or data may be damaged.
	SeverityCritical Severity = "critical"
	// SeverityWarning: the service runs, but a means of protecting it is lost.
	SeverityWarning Severity = "warning"
	// SeverityCaution: performance or state has degraded and needs a look.
	SeverityCaution Severity = "caution"
	// SeverityInfo: recovery or a completed action.
	SeverityInfo Severity = "info"
)

// severities lists the severities, most severe first.
var severities = []Severity{SeverityCritical, SeverityWarning, SeverityCaution, SeverityInfo}

// moreSevere returns the more severe of two severities.
func moreSevere(a, b Severity) Severity {
	if slices.Index(severities, b) < slices.Index(severities, a) {
		return b
	}
	return a
}

// Action is a recommended response. The agent only recommends it; carrying it
// out is the framework's, after approval.
type Action string

// Actions.
const (
	ActionObserve           Action = "observe"
	ActionRestartService    Action = "restart_service"
	ActionFailover          Action = "failover"
	ActionRestoreFromBackup Action = "restore_from_backup"
	ActionInvestigate       Action = "investigate"
)

// needsApproval reports whether an action changes the service and so is
// requested only once an operator approves it. In the prototype every such
// action is.
func needsApproval(a Action) bool {
	switch a {
	case ActionRestartService, ActionFailover, ActionRestoreFromBackup:
		return true
	default:
		return false
	}
}

// FaultType is a confirmed kind of fault.
type FaultType string

// Fault types.
const (
	FaultSplitBrain FaultType = "split_brain"
	// FaultPrimaryNodeDown: neither the framework nor the standby hears from
	// the primary.
	FaultPrimaryNodeDown FaultType = "primary_node_down"
	// FaultMgmtLinkLost: the framework does not hear from the primary, but the
	// standby still replicates with it.
	FaultMgmtLinkLost FaultType = "mgmt_link_lost"
	// FaultPrimaryServiceStopped: the primary reports in, its service down.
	FaultPrimaryServiceStopped FaultType = "primary_service_stopped"
	// FaultAPIDegraded: the service runs but its API fails or is slow.
	FaultAPIDegraded FaultType = "api_degraded"
)

// fault is what a confirmed fault type implies.
type fault struct {
	severity Severity
	action   Action
	// note qualifies the action for the operator, in Korean like the rest of
	// the report.
	note string
}

// faults maps each fault type to its severity and recommended action.
var faults = map[FaultType]fault{
	// Two writers: an operator has to look before anything else happens, and
	// nothing is done automatically.
	FaultSplitBrain:      {severity: SeverityCritical, action: ActionInvestigate, note: "자동 조치 금지"},
	FaultPrimaryNodeDown: {severity: SeverityCritical, action: ActionFailover},
	// The service may well be running; what is lost is the framework's view
	// of it and its control over it.
	FaultMgmtLinkLost: {severity: SeverityWarning, action: ActionInvestigate,
		note: "전환 대상 아님: 운영 노드가 대기와 복제 연결을 유지함. 운영 노드의 에이전트와 관리망을 확인"},
	FaultPrimaryServiceStopped: {severity: SeverityCritical, action: ActionRestartService},
	// A degraded API, not a stopped one, is a caution. Only the AI inference
	// layer confirms it, with the action it chose from the cause scope.
	FaultAPIDegraded: {severity: SeverityCaution, action: ActionObserve},
}

// provisionalSeverity is an unconfirmed incident's severity, taken from the
// framework's verdict until a layer confirms the fault: the verdict says the
// group needs attention or is in error, not what the fault does to the
// service, so neither maps to critical.
func provisionalSeverity(verdict string) Severity {
	if verdict == "error" {
		return SeverityWarning
	}
	return SeverityCaution
}

// PreconditionStatus is the outcome of checking a precondition.
type PreconditionStatus string

// Precondition outcomes.
const (
	PreconditionMet   PreconditionStatus = "met"
	PreconditionUnmet PreconditionStatus = "unmet"
	// PreconditionUnverifiable: the agent cannot check it from what it is
	// given; the operator confirms it in the approval.
	PreconditionUnverifiable PreconditionStatus = "unverifiable"
)

// Preconditions an action is checked against.
const (
	PreFailoverPending     = "group_failover_pending"
	PreStandbyReady        = "standby_ready"
	PrePrimaryFenced       = "primary_fenced"
	PreStandbyDataCurrent  = "standby_data_current"
	PrePrimaryReportFresh  = "primary_report_fresh"
	PreRestartsWithinLimit = "restarts_within_limit"
)

// Precondition is one condition an action needs before it may be requested,
// checked by rule and never by inference.
type Precondition struct {
	Code   string             `json:"code"`
	Status PreconditionStatus `json:"status"`
	// Detail says what was found or what the operator must confirm.
	Detail   string        `json:"detail,omitempty"`
	Evidence []EvidenceRef `json:"evidence,omitempty"`
}

// preconditions checks what an action needs.
func preconditions(c *Context, a Action) []Precondition {
	switch a {
	case ActionFailover:
		return []Precondition{
			failoverPending(c),
			standbyReady(c),
			{Code: PrePrimaryFenced, Status: PreconditionUnverifiable,
				Detail:   "운영 인스턴스의 정지를 에이전트가 확인할 수 없음. 운영자가 직접 정지하고 승인 때 기록(--fenced-instance, --fence-method)",
				Evidence: c.cite("primary.report_age_s")},
			{Code: PreStandbyDataCurrent, Status: PreconditionUnverifiable,
				Detail:   "운영 노드가 침묵한 뒤의 쓰기가 대기에 있는지 입증할 수 없음. 승인 때 손실 가능성 수용(--accept-data-loss)",
				Evidence: c.cite("primary.report_age_s", "standby.drbd.disk")},
		}
	case ActionRestartService:
		return []Precondition{
			{Code: PrePrimaryReportFresh, Status: statusOf(c.fresh(rolePrimary)),
				Evidence: c.cite("primary.report_age_s")},
			{Code: PreRestartsWithinLimit, Status: PreconditionUnverifiable,
				Detail: "재기동 횟수는 아직 수집하지 않음"},
		}
	default:
		return nil
	}
}

// failoverPending: the framework starts a failover only from this state.
func failoverPending(c *Context) Precondition {
	p := Precondition{Code: PreFailoverPending, Evidence: c.cite("group.state")}
	if c.value("group.state") == "failover_pending" {
		p.Status = PreconditionMet
		return p
	}
	p.Status = PreconditionUnmet
	p.Detail = fmt.Sprintf("그룹 상태가 %s: 프레임워크는 failover_pending에서만 장애 전환을 시작함", c.value("group.state"))
	return p
}

// standbyReady: the standby reports in, its data is UpToDate and it sees the
// GPUs the service needs.
func standbyReady(c *Context) Precondition {
	p := Precondition{Code: PreStandbyReady,
		Evidence: c.cite("standby.report_age_s", "standby.drbd.disk", "standby.gpu.count")}
	var problems []string
	if !c.fresh(roleStandby) {
		problems = append(problems, "대기 노드 보고가 최신이 아님")
	}
	if disk := c.value("standby.drbd.disk"); disk != "UpToDate" {
		problems = append(problems, "대기 디스크가 "+orUnknown(disk))
	}
	if want := c.Target.ExpectedGPUs; want > 0 {
		if seen, err := strconv.Atoi(c.value("standby.gpu.count")); err != nil || seen < want {
			problems = append(problems, fmt.Sprintf("대기 GPU %s개, 필요 %d개", orUnknown(c.value("standby.gpu.count")), want))
		}
	}
	if len(problems) == 0 {
		p.Status = PreconditionMet
		return p
	}
	p.Status = PreconditionUnmet
	p.Detail = strings.Join(problems, ", ")
	return p
}

func statusOf(ok bool) PreconditionStatus {
	if ok {
		return PreconditionMet
	}
	return PreconditionUnmet
}

func orUnknown(s string) string {
	if s == "" {
		return "알 수 없음"
	}
	return s
}
