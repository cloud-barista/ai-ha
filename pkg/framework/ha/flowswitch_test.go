package ha

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
	"github.com/cloud-barista/ai-ha/pkg/framework/job"
	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests cover what switching adds to the flows: the conflict watch in the
// report's transaction, the switch of roles, fences and transition records, and
// the acknowledgement's new rules. They use the setup flow as the operation the
// machinery acts on.

var (
	bothPrimary = &model.HAReplicationStatus{Role: "Primary", PeerRole: "Primary", Connection: "Connected",
		Disk: "UpToDate", PeerDisk: "UpToDate"}
	peerPrimary = &model.HAReplicationStatus{Role: "Secondary", PeerRole: "Primary", Connection: "Connected",
		Disk: "UpToDate", PeerDisk: "UpToDate"}
)

// story lists the group's events after seq as kind:to, leaving out the
// verdicts, which every report may change.
func (e *flowEnv) story(after int64) []string {
	e.t.Helper()
	_, events, err := NewService(e.store, nil, nil, Timings{ReportInterval: 30 * time.Second, StaleAfter: flowStale},
		nil).Events(e.ctx, e.gs.GroupID, after, 100)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, ev := range events {
		if ev.Kind != EventVerdictChanged {
			out = append(out, ev.Kind+":"+ev.To)
		}
	}
	return out
}

func (e *flowEnv) eventSeq() int64 {
	e.t.Helper()
	gs, err := e.store.Get(e.ctx, e.gs.GroupID)
	if err != nil {
		e.t.Fatal(err)
	}
	return gs.EventSeq
}

// toPrimaryStep runs a setup up to its second step, the primary's, which is
// left queued.
func (e *flowEnv) toPrimaryStep() Flow {
	e.t.Helper()
	e.report(RolePrimary, resourceAbsent)
	e.report(RoleStandby, resourceAbsent)
	_, flow, err := e.flows.Setup(e.ctx, e.gs.Name, "test", SetupOptions{})
	if err != nil {
		e.t.Fatalf("setup: %v", err)
	}
	e.runJob(RoleStandby, flow.Jobs[0].JobID, job.OutcomeCompleted, model.ReplicationJobResult{DiskBytes: 8 << 30})
	e.reportAfterJob(RoleStandby, upSecondary)
	e.advance()
	f := e.latest()
	if f.Step != 2 || len(f.Jobs) != 2 {
		e.t.Fatalf("after the standby: %+v", f)
	}
	return f
}

func (e *flowEnv) jobStatus(jobID string) job.Status {
	e.t.Helper()
	j, _, err := job.NewPGStore(e.store.pool).Get(e.ctx, jobID)
	if err != nil {
		e.t.Fatal(err)
	}
	return j.Status
}

// A report that contradicts the flow stops it in the report's own
// transaction, and the step that had not started is ended with it.
func TestAConflictStopsTheFlowInTheReportsTransaction(t *testing.T) {
	e := newFlowEnv(t)
	f := e.toPrimaryStep()
	seq := e.eventSeq()

	e.report(RoleStandby, bothPrimary)

	got := e.latest()
	if got.Status != FlowFailed || !strings.Contains(got.Message, "Stopped: the standby ("+e.gs.Standby.SystemID+
		") reports both itself and its peer Primary") {
		t.Fatalf("flow = %+v", got)
	}
	if strings.Contains(got.Message, "was running") {
		t.Errorf("message %q names a running job; the step had not started", got.Message)
	}
	if s := e.state(); s != StateError {
		t.Fatalf("state = %s, want error", s)
	}
	if s := e.jobStatus(f.Jobs[1].JobID); s != job.StatusFailed {
		t.Errorf("the primary's queued step is %s, want failed", s)
	}
	want := []string{EventFlowConflict + ":" + f.FlowID, EventFlowEnded + ":failed", EventStateChanged + ":error"}
	if story := e.story(seq); !slices.Equal(story, want) {
		t.Errorf("events = %v, want %v", story, want)
	}

	// The next report cannot undo it, and no tick moves the flow again.
	e.report(RoleStandby, upSecondary)
	e.advance()
	if got := e.latest(); got.Status != FlowFailed || got.FlowID != f.FlowID {
		t.Fatalf("after the next report: %+v", got)
	}
	if s := e.state(); s != StateError {
		t.Fatalf("state = %s, want error", s)
	}
}

// A step already running when the flow stops is asked to stop, and the group
// stays held until it does.
func TestAConflictAsksTheRunningStepToStop(t *testing.T) {
	e := newFlowEnv(t)
	f := e.toPrimaryStep()
	primaryJob := f.Jobs[1].JobID

	contact := func() *time.Time {
		t.Helper()
		var at *time.Time
		if err := e.store.pool.QueryRow(e.ctx, `SELECT last_contact_at FROM ha_nodes WHERE system_id = $1`,
			e.gs.Primary.SystemID).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	before := contact()

	who := job.Identity{AgentID: "agent-primary", SystemID: e.gs.Primary.SystemID}
	claimed, err := e.jobs.Claim(e.ctx, who, primaryJob, randomHex(t, 16))
	if err != nil {
		t.Fatal(err)
	}
	progress := func(seq int64) job.Reported {
		t.Helper()
		r, err := e.jobs.RecordProgress(e.ctx, who, primaryJob, claimed.Attempt.AttemptID, claimed.LeaseToken,
			job.Progress{Seq: seq, Phase: "start"})
		if err != nil {
			t.Fatalf("progress %d: %v", seq, err)
		}
		return r
	}
	progress(1)
	// A job's progress is not a health report: it locks the job, not the
	// group, and is not contact.
	if after := contact(); before == nil || after == nil || !after.Equal(*before) {
		t.Fatalf("contact moved from %v to %v on a job's progress", before, after)
	}

	// The node the step promotes sees its peer as Primary.
	e.report(RolePrimary, peerPrimary)

	got := e.latest()
	if got.Status != FlowFailed || !strings.Contains(got.Message, "which this operation promotes") ||
		!strings.Contains(got.Message, "job "+primaryJob+" was running when the operation stopped") {
		t.Fatalf("flow = %+v", got)
	}
	if s := e.jobStatus(primaryJob); s != job.StatusCancelling {
		t.Fatalf("the running step is %s, want cancelling", s)
	}
	if r := progress(2); !r.CancelRequested {
		t.Fatal("the agent was not told to stop")
	}
	if _, err := e.flows.Acknowledge(e.ctx, e.gs.Name, "op"); !errors.Is(err, ErrSystemBusy) {
		t.Fatalf("acknowledged while the step was still running: %v", err)
	}

	if _, err := e.jobs.RecordResult(e.ctx, who, primaryJob, claimed.Attempt.AttemptID, claimed.LeaseToken,
		job.Result{Outcome: job.OutcomeCancelled, Message: "stopped"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.flows.Acknowledge(e.ctx, e.gs.Name, "op"); err != nil {
		t.Fatalf("acknowledge once the step ended: %v", err)
	}
}

// Measured under another assignment, a report is not judged against the flow.
func TestAReportUnderAnotherRoleDoesNotStopTheFlow(t *testing.T) {
	e := newFlowEnv(t)
	e.toPrimaryStep()
	req := model.AgentHealthReq{CollectedAt: time.Now().UTC(), GroupID: e.gs.GroupID, Role: string(RolePrimary),
		Hostname: "host-standby", Replication: bothPrimary, HAReportVersion: model.CurrentHAReportVersion}
	_, recorded, err := e.store.Report(e.ctx, e.gs.Standby.SystemID, "agent-standby", req,
		func(g GroupStatus) Change { return Assess(g, flowStale) })
	if err != nil || recorded {
		t.Fatalf("recorded = %v, err = %v", recorded, err)
	}
	if got := e.latest(); got.Status != FlowRunning {
		t.Fatalf("flow = %+v", got)
	}
}

// "During the flow" is decided by the lock, not the clock. A report whose
// transaction began before the flow started, and waited for the group behind
// it, is still judged against the flow.
func TestAReportThatWaitedForTheFlowIsJudgedAgainstIt(t *testing.T) {
	e := newFlowEnv(t)
	e.report(RolePrimary, resourceAbsent)
	e.report(RoleStandby, resourceAbsent)

	starter, err := e.store.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = starter.Rollback(context.Background()) }()
	var starterPID int
	if err := starter.QueryRow(e.ctx, `SELECT pg_backend_pid()`).Scan(&starterPID); err != nil {
		t.Fatal(err)
	}
	if _, err := starter.Exec(e.ctx, `SELECT 1 FROM ha_groups WHERE group_id = $1 FOR UPDATE`, e.gs.GroupID); err != nil {
		t.Fatal(err)
	}
	flowID := randomHex(t, 8)
	if _, err := starter.Exec(e.ctx, `
INSERT INTO ha_flows (flow_id, group_id, kind, status, step) VALUES ($1, $2, 'setup', 'running', 1)`,
		flowID, e.gs.GroupID); err != nil {
		t.Fatal(err)
	}
	if _, err := starter.Exec(e.ctx, `UPDATE ha_groups SET state = 'configuring' WHERE group_id = $1`, e.gs.GroupID); err != nil {
		t.Fatal(err)
	}

	reported := make(chan error, 1)
	go func() {
		req := model.AgentHealthReq{CollectedAt: time.Now().UTC(), GroupID: e.gs.GroupID, Role: string(RoleStandby),
			Hostname: "host-standby", Replication: bothPrimary, HAReportVersion: model.CurrentHAReportVersion}
		_, _, err := e.store.Report(e.ctx, e.gs.Standby.SystemID, "agent-standby", req,
			func(g GroupStatus) Change { return Assess(g, flowStale) })
		reported <- err
	}()
	waitBlockedBy(t, e.store.pool, starterPID)
	if err := starter.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-reported; err != nil {
		t.Fatalf("report: %v", err)
	}
	if got := e.latest(); got.FlowID != flowID || got.Status != FlowFailed || !strings.HasPrefix(got.Message, "Stopped:") {
		t.Fatalf("flow = %+v", got)
	}
}

// waitBlockedBy waits until some session waits on a lock pid holds.
func waitBlockedBy(t *testing.T, pool *pgxpool.Pool, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY (pg_blocking_pids(pid))`, pid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the report never waited for the group")
}

// The roles switch in the transaction that moves the flow on: with the next
// step's job, or not at all. What belongs to the system stays with it.
func TestRolesSwitchWithTheStepThatFollows(t *testing.T) {
	e := newFlowEnv(t)
	e.report(RolePrimary, upPrimary)
	e.report(RoleStandby, upSecondary)
	_, flow, err := e.flows.Setup(e.ctx, e.gs.Name, "test", SetupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.pool.Exec(e.ctx, `
UPDATE ha_nodes SET fenced = true, fenced_by_flow = 'earlier' WHERE system_id = $1`, e.gs.Standby.SystemID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.pool.Exec(e.ctx, `
UPDATE ha_groups SET link_down_since = now(), primary_failing_since = now() WHERE group_id = $1`, e.gs.GroupID); err != nil {
		t.Fatal(err)
	}
	before, err := e.store.Get(e.ctx, e.gs.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	promote := func(jobID string) func(AdvanceContext) (FlowMove, error) {
		return func(c AdvanceContext) (FlowMove, error) {
			return FlowMove{Kind: MoveNext, SwapRoles: true, Jobs: []PlannedJob{{
				JobID: jobID, SystemID: c.Group.Standby.SystemID, Kind: job.KindHAPromote, Spec: json.RawMessage(`{}`),
			}}}, nil
		}
	}

	// The step's job cannot be issued (its ID is taken): the roles stay.
	if err := e.store.AdvanceFlow(e.ctx, flow.FlowID, promote(flow.Jobs[0].JobID), time.Minute); err == nil {
		t.Fatal("a step with a duplicate job was issued")
	}
	if gs, _ := e.store.Get(e.ctx, e.gs.GroupID); gs.Primary.SystemID != before.Primary.SystemID || gs.Primary.Report == nil {
		t.Fatalf("the roles switched without their step: primary %s", gs.Primary.SystemID)
	}

	seq := e.eventSeq()
	promoteJob := randomHex(t, 8)
	if err := e.store.AdvanceFlow(e.ctx, flow.FlowID, promote(promoteJob), time.Minute); err != nil {
		t.Fatal(err)
	}
	after, err := e.store.Get(e.ctx, e.gs.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	p, s := after.Primary, after.Standby
	if p.SystemID != before.Standby.SystemID || s.SystemID != before.Primary.SystemID {
		t.Fatalf("primary %s, standby %s: not switched", p.SystemID, s.SystemID)
	}
	if p.Report != nil || p.ReceivedAt != nil || s.Report != nil || s.ReceivedAt != nil {
		t.Error("reports measured under the old roles were kept")
	}
	if p.NodeID != before.Standby.NodeID || p.Disk != before.Standby.Disk || p.Address != before.Standby.Address ||
		!p.Fenced || p.FencedByFlow != "earlier" || p.LastContactAt == nil || !p.LastContactAt.Equal(*before.Standby.LastContactAt) {
		t.Errorf("the new primary lost what is its system's: %+v", p)
	}
	if after.LinkDownSince != nil || after.PrimaryFailingSince != nil {
		t.Error("conditions timed against the old primary were kept")
	}
	if f := e.latest(); f.Step != 2 || f.Jobs[len(f.Jobs)-1].JobID != promoteJob || f.Jobs[len(f.Jobs)-1].SystemID != p.SystemID {
		t.Fatalf("flow = %+v", f)
	}
	want := []string{EventRoleChanged + ":" + p.SystemID}
	if story := e.story(seq); !slices.Equal(story, want) {
		t.Errorf("events = %v, want %v", story, want)
	}

	// And back, as a flow that completes with the switch does.
	if err := e.store.AdvanceFlow(e.ctx, flow.FlowID, func(AdvanceContext) (FlowMove, error) {
		return FlowMove{Kind: MoveComplete, SwapRoles: true, To: StateDegraded}, nil
	}, time.Minute); err != nil {
		t.Fatal(err)
	}
	back, err := e.store.Get(e.ctx, e.gs.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	if back.Primary.SystemID != before.Primary.SystemID || back.State != StateDegraded {
		t.Fatalf("after switching back: primary %s, state %s", back.Primary.SystemID, back.State)
	}
	if s := e.jobStatus(promoteJob); s != job.StatusFailed {
		t.Errorf("the step left queued is %s, want failed", s)
	}
}

// A move that only waits or fails cannot switch roles.
func TestOnlyAMoveOnSwitchesRoles(t *testing.T) {
	e := newFlowEnv(t)
	e.report(RolePrimary, resourceAbsent)
	e.report(RoleStandby, resourceAbsent)
	_, flow, err := e.flows.Setup(e.ctx, e.gs.Name, "test", SetupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, mv := range []FlowMove{{Kind: MoveWait, SwapRoles: true}, {Kind: MoveFail, Unfence: true}} {
		if err := e.store.AdvanceFlow(e.ctx, flow.FlowID, func(AdvanceContext) (FlowMove, error) { return mv, nil },
			time.Minute); err == nil {
			t.Errorf("move %+v was applied", mv)
		}
	}
	if gs, _ := e.store.Get(e.ctx, e.gs.GroupID); gs.Primary.SystemID != e.gs.Primary.SystemID {
		t.Fatal("the roles switched")
	}
}

// A flow that relies on a node being stopped fences it as it starts, and its
// record is written with it. A plan that cannot be carried out writes neither.
func TestAFlowStartFencesAndRecordsTheTransition(t *testing.T) {
	e := newFlowEnv(t)
	confirmed := time.Now().UTC().Truncate(time.Microsecond)
	plan := func(flowID, fenceID string) func(StartContext) (FlowStart, error) {
		return func(c StartContext) (FlowStart, error) {
			return FlowStart{
				FlowID: flowID, Kind: "failover", RequestedBy: "cli", To: StateSwitching, Fence: fenceID,
				Transition: &Transition{
					FromPrimary: c.Group.Primary.SystemID, ToPrimary: c.Group.Standby.SystemID,
					Approval:       model.HAApproval{ApprovedBy: "lead", Reason: "primary lost", IncidentID: "inc-1"},
					FencedSystemID: c.Group.Primary.SystemID, FencedInstance: "i-0abc", FenceMethod: "stop",
					FenceConfirmedAt: &confirmed, DataLossAccepted: true,
				},
			}, nil
		}
	}

	if _, _, err := e.store.StartFlow(e.ctx, e.gs.Name, plan(randomHex(t, 8), "not-a-node"), time.Minute); err == nil {
		t.Fatal("a fence on a system outside the group was accepted")
	}
	var flows, transitions int
	if err := e.store.pool.QueryRow(e.ctx, `
SELECT (SELECT count(*) FROM ha_flows WHERE group_id = $1), (SELECT count(*) FROM ha_transitions WHERE group_id = $1)`,
		e.gs.GroupID).Scan(&flows, &transitions); err != nil {
		t.Fatal(err)
	}
	if flows != 0 || transitions != 0 {
		t.Fatalf("a refused start left %d flow(s) and %d record(s)", flows, transitions)
	}

	seq := e.eventSeq()
	flowID := randomHex(t, 8)
	if _, _, err := e.store.StartFlow(e.ctx, e.gs.Name, plan(flowID, e.gs.Primary.SystemID), time.Minute); err != nil {
		t.Fatal(err)
	}
	gs, err := e.store.Get(e.ctx, e.gs.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	if !gs.Primary.Fenced || gs.Primary.FencedByFlow != flowID || gs.Standby.Fenced {
		t.Fatalf("primary fenced=%v by %q, standby fenced=%v", gs.Primary.Fenced, gs.Primary.FencedByFlow, gs.Standby.Fenced)
	}
	var (
		from, to, approvedBy, reason, incident, fenced, instance, method string
		at                                                               time.Time
		loss                                                             bool
	)
	if err := e.store.pool.QueryRow(e.ctx, `
SELECT from_primary, to_primary, approved_by, reason, incident_id, fenced_system_id, fenced_instance, fence_method,
       fence_confirmed_at, data_loss_accepted
  FROM ha_transitions WHERE flow_id = $1 AND kind = 'failover'`, flowID).Scan(
		&from, &to, &approvedBy, &reason, &incident, &fenced, &instance, &method, &at, &loss); err != nil {
		t.Fatal(err)
	}
	if from != e.gs.Primary.SystemID || to != e.gs.Standby.SystemID || approvedBy != "lead" || reason != "primary lost" ||
		incident != "inc-1" || fenced != e.gs.Primary.SystemID || instance != "i-0abc" || method != "stop" ||
		!at.Equal(confirmed) || !loss {
		t.Errorf("record = %s %s %s %s %s %s %s %s %s %v", from, to, approvedBy, reason, incident, fenced, instance, method, at, loss)
	}
	want := []string{EventFlowStarted + ":failover", EventNodeFenced + ":" + e.gs.Primary.SystemID, EventStateChanged + ":switching"}
	if story := e.story(seq); !slices.Equal(story, want) {
		t.Errorf("events = %v, want %v", story, want)
	}
}

// A setup is refused while a node is fenced: the fence outlived a teardown
// that failed, and a fenced standby could never be promoted.
func TestSetupIsRefusedWhileANodeIsFenced(t *testing.T) {
	e := newFlowEnv(t)
	e.report(RolePrimary, resourceAbsent)
	e.report(RoleStandby, resourceAbsent)
	if _, err := e.store.pool.Exec(e.ctx, `UPDATE ha_nodes SET fenced = true, fenced_by_flow = 'old' WHERE system_id = $1`,
		e.gs.Standby.SystemID); err != nil {
		t.Fatal(err)
	}
	_, _, err := e.flows.Setup(e.ctx, e.gs.Name, "test", SetupOptions{})
	if !errors.Is(err, ErrWrongState) || !strings.Contains(err.Error(), e.gs.Standby.SystemID+") is fenced; run ha teardown first") {
		t.Fatalf("err = %v", err)
	}
}

// A teardown that completes shows both nodes down, so the fences it finds no
// longer hold: it lifts them, with the flow that recorded them.
func TestTeardownLiftsTheFences(t *testing.T) {
	e := newFlowEnv(t)
	if _, err := e.store.pool.Exec(e.ctx, `UPDATE ha_groups SET state = 'degraded' WHERE group_id = $1`, e.gs.GroupID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.pool.Exec(e.ctx, `UPDATE ha_nodes SET fenced = true, fenced_by_flow = 'old' WHERE system_id = $1`,
		e.gs.Standby.SystemID); err != nil {
		t.Fatal(err)
	}
	e.report(RolePrimary, upPrimary)
	e.report(RoleStandby, upSecondary)
	_, flow, err := e.flows.Teardown(e.ctx, e.gs.Name, "test")
	if err != nil {
		t.Fatal(err)
	}
	e.runJob(RolePrimary, flow.Jobs[0].JobID, job.OutcomeCompleted, model.ReplicationJobResult{})
	e.reportAfterJob(RolePrimary, resourceAbsent)
	e.advance()
	if gs, _ := e.store.Get(e.ctx, e.gs.GroupID); !gs.Standby.Fenced {
		t.Fatal("the fence was lifted before both nodes were down")
	}
	f := e.latest()
	e.runJob(RoleStandby, f.Jobs[1].JobID, job.OutcomeCompleted, model.ReplicationJobResult{})
	e.reportAfterJob(RoleStandby, resourceAbsent)
	seq := e.eventSeq()
	e.advance()

	gs, err := e.store.Get(e.ctx, e.gs.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	if gs.State != StateRegistered || gs.Standby.Fenced || gs.Standby.FencedByFlow != "" {
		t.Fatalf("state %s, standby fenced=%v by %q", gs.State, gs.Standby.Fenced, gs.Standby.FencedByFlow)
	}
	want := []string{EventNodeUnfenced + ":" + e.gs.Standby.SystemID, EventFlowEnded + ":completed", EventStateChanged + ":registered"}
	if story := e.story(seq); !slices.Equal(story, want) {
		t.Errorf("events = %v, want %v", story, want)
	}
}

func TestAcknowledgeAfterSwitching(t *testing.T) {
	t.Run("a failed switch goes to degraded", func(t *testing.T) {
		// Replication is still up after a switch fails; registered would let
		// a setup be asked for over it.
		e := newFlowEnv(t)
		if _, err := e.store.pool.Exec(e.ctx, `
INSERT INTO ha_flows (flow_id, group_id, kind, status, step, finished_at) VALUES ($1, $2, 'switchover', 'failed', 1, now())`,
			randomHex(t, 8), e.gs.GroupID); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.pool.Exec(e.ctx, `UPDATE ha_groups SET state = 'error' WHERE group_id = $1`, e.gs.GroupID); err != nil {
			t.Fatal(err)
		}
		gs, err := e.flows.Acknowledge(e.ctx, e.gs.Name, "op")
		if err != nil || gs.State != StateDegraded {
			t.Fatalf("state = %s, err = %v", gs.State, err)
		}
	})
	t.Run("a step whose outcome is unknown", func(t *testing.T) {
		e := newFlowEnv(t)
		e.report(RolePrimary, resourceAbsent)
		e.report(RoleStandby, resourceAbsent)
		_, flow, err := e.flows.Setup(e.ctx, e.gs.Name, "test", SetupOptions{})
		if err != nil {
			t.Fatal(err)
		}
		standbyJob := flow.Jobs[0].JobID
		who := job.Identity{AgentID: "agent-standby", SystemID: e.gs.Standby.SystemID}
		claimed, err := e.jobs.Claim(e.ctx, who, standbyJob, randomHex(t, 16))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.jobs.RecordProgress(e.ctx, who, standbyJob, claimed.Attempt.AttemptID, claimed.LeaseToken,
			job.Progress{Seq: 1, Phase: "start"}); err != nil {
			t.Fatal(err)
		}
		// The agent goes quiet partway, and its lease runs out.
		if _, err := e.store.pool.Exec(e.ctx, `UPDATE attempts SET lease_expires_at = now() - interval '1 second'
 WHERE attempt_id = $1`, claimed.Attempt.AttemptID); err != nil {
			t.Fatal(err)
		}
		if _, err := job.NewPGStore(e.store.pool).Sweep(e.ctx, time.Minute); err != nil {
			t.Fatal(err)
		}
		e.advance()
		if s := e.state(); s != StateError {
			t.Fatalf("state = %s, want error", s)
		}

		_, err = e.flows.Acknowledge(e.ctx, e.gs.Name, "op")
		if !errors.Is(err, ErrNodeSilent) || !strings.Contains(err.Error(), "measured after job "+standbyJob+" ended") {
			t.Fatalf("err = %v", err)
		}
		// Its first report was measured under an answer from before the job
		// ended; only the next one shows the node after it.
		e.report(RoleStandby, upSecondary)
		if _, err := e.flows.Acknowledge(e.ctx, e.gs.Name, "op"); !errors.Is(err, ErrNodeSilent) {
			t.Fatalf("acknowledged on a report measured before the job ended: %v", err)
		}
		e.report(RoleStandby, upSecondary)
		gs, err := e.flows.Acknowledge(e.ctx, e.gs.Name, "op")
		if err != nil || gs.State != StateRegistered {
			t.Fatalf("state = %s, err = %v", gs.State, err)
		}
	})
}

// A database made before switching has the flow kinds of setup alone, a role
// constraint checked row by row and no contact. Migrate brings it up to date
// without touching its rows, and leaves it alone when run again.
func TestMigrateAddsSwitchingToAnOlderDatabase(t *testing.T) {
	ctx := context.Background()
	pool := isolatedHASchema(t)

	beforeSwitching, _, ok := strings.Cut(schemaSQL, "-- Added with switching")
	if !ok {
		t.Fatal("schema.sql no longer marks where the switching additions begin")
	}
	if _, err := pool.Exec(ctx, beforeSwitching); err != nil {
		t.Fatalf("create the tables from before switching: %v", err)
	}
	// Before switching, ha_flows checked its kind inline.
	if _, err := pool.Exec(ctx, `
ALTER TABLE ha_flows ADD CONSTRAINT ha_flows_kind_check CHECK (kind IN ('setup', 'teardown'));
INSERT INTO ha_groups (group_id, name, state, resource, service) VALUES ('g', 'old', 'protected', '{}', '{}');
INSERT INTO ha_nodes (system_id, group_id, role, address, report_received_at)
VALUES ('p', 'g', 'primary', '10.0.1.10', '2026-11-20T01:02:03Z'), ('s', 'g', 'standby', '10.0.2.10', NULL);
INSERT INTO ha_flows (flow_id, group_id, kind, status, step) VALUES ('f', 'g', 'setup', 'completed', 2);`); err != nil {
		t.Fatal(err)
	}

	// Run again, it rebuilds nothing: rebuilding locks the tables.
	constraints := func() []uint32 {
		t.Helper()
		var flowKinds, roles uint32
		if err := pool.QueryRow(ctx, `
SELECT (SELECT oid FROM pg_constraint WHERE conrelid = 'ha_flows'::regclass AND conname = 'ha_flows_kind_check'),
       (SELECT oid FROM pg_constraint WHERE conrelid = 'ha_nodes'::regclass AND conname = 'ha_nodes_group_role_unique')`).
			Scan(&flowKinds, &roles); err != nil {
			t.Fatal(err)
		}
		return []uint32{flowKinds, roles}
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	first := constraints()
	for range 2 {
		if err := Migrate(ctx, pool); err != nil {
			t.Fatalf("migrate again: %v", err)
		}
	}
	if again := constraints(); !slices.Equal(again, first) {
		t.Errorf("constraints rebuilt on a database already up to date: %v, then %v", first, again)
	}
	var contact *time.Time
	if err := pool.QueryRow(ctx, `SELECT last_contact_at FROM ha_nodes WHERE system_id = 'p'`).Scan(&contact); err != nil {
		t.Fatal(err)
	}
	if contact == nil || !contact.Equal(time.Date(2026, 11, 20, 1, 2, 3, 0, time.UTC)) {
		t.Errorf("contact = %v, want the last recorded report", contact)
	}
	var deferrable bool
	if err := pool.QueryRow(ctx, `
SELECT condeferrable FROM pg_constraint WHERE conrelid = 'ha_nodes'::regclass AND conname = 'ha_nodes_group_role_unique'`).
		Scan(&deferrable); err != nil || !deferrable {
		t.Fatalf("role constraint deferrable = %v (%v)", deferrable, err)
	}
	// The switch the constraint now allows, and the one it still refuses.
	if _, err := pool.Exec(ctx, swapRolesSQL, "g"); err != nil {
		t.Fatalf("switch roles: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE ha_nodes SET role = 'primary' WHERE group_id = 'g'`); err == nil {
		t.Fatal("two primaries were accepted")
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO ha_flows (flow_id, group_id, kind, status, step) VALUES ('f2', 'g', 'switchover', 'running', 1);
INSERT INTO ha_transitions (flow_id, group_id, kind, from_primary, to_primary, approved_by)
VALUES ('f2', 'g', 'switchover', 'p', 's', 'lead');
UPDATE ha_nodes SET fenced_by_flow = 'f2' WHERE system_id = 's';`); err != nil {
		t.Fatalf("write what switching adds: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ha_flows (flow_id, group_id, kind, status, step) VALUES ('f3', 'g', 'dissolve', 'running', 1)`); err == nil {
		t.Fatal("a flow kind nobody defined was accepted")
	}
}

// isolatedHASchema returns a pool whose tables live in a schema of their own,
// dropped after the test.
func isolatedHASchema(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := testDSN(t)
	ctx := context.Background()
	schema := "ha_migrate_" + randomHex(t, 4)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP SCHEMA `+schema+` CASCADE`) })
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
