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
)

// inSyncAs is a node's replication state in a pair in sync.
func inSyncAs(role string) *model.HAReplicationStatus {
	peer := "Secondary"
	if role == "Secondary" {
		peer = "Primary"
	}
	zero := int64(0)
	return &model.HAReplicationStatus{Role: role, PeerRole: peer, Connection: "Connected", Sync: "Established",
		Disk: "UpToDate", PeerDisk: "UpToDate", OutOfSyncBytes: &zero}
}

// steppedDown is the old primary once it is Secondary, its peer not yet
// promoted.
func steppedDown() *model.HAReplicationStatus {
	r := inSyncAs("Secondary")
	r.PeerRole = "Secondary"
	return r
}

func finalSyncOK() *model.HAFinalSync {
	zero := int64(0)
	return &model.HAFinalSync{Connection: "Connected", Replication: "Established", Disk: "UpToDate",
		PeerDisk: "UpToDate", OutOfSyncBytes: &zero}
}

// serving makes n's report show the service up, as the evaluator asks of a
// primary.
func serving(n Node) Node {
	r := *n.Report
	r.Service = &model.HAUnitCheck{LoadState: "loaded", ActiveState: "active", SubState: "running"}
	r.Port = &model.HAPortCheck{Address: "127.0.0.1:8000", Open: true}
	r.HealthAPI = &model.HAHTTPCheck{URL: "http://127.0.0.1:8000/healthz", StatusCode: 200}
	n.Report = &r
	return n
}

func TestDecideSwitchover(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	finished := now.Add(-30 * time.Second)
	long := now.Add(-5 * time.Minute)
	stale := 90 * time.Second
	result := func(fs *model.HAFinalSync) model.ReplicationJobResult {
		return model.ReplicationJobResult{Role: "Secondary", Disk: "UpToDate", FinalSync: fs}
	}
	withFS := func(edit func(*model.HAFinalSync)) model.ReplicationJobResult {
		fs := finalSyncOK()
		edit(fs)
		return result(fs)
	}
	// After the switch: s is the primary, p the standby.
	switched := func(gs *GroupStatus) {
		gs.Primary, gs.Standby = gs.Standby, gs.Primary
		gs.Primary.Role, gs.Standby.Role = RolePrimary, RoleStandby
	}
	newPrimary := func(edit func(*model.AgentHealthReq)) func(*GroupStatus) {
		return func(gs *GroupStatus) {
			switched(gs)
			gs.Primary = serving(withReport(gs.Primary, now, inSyncAs("Primary")))
			if edit != nil {
				edit(gs.Primary.Report)
			}
		}
	}
	oldPrimaryDown := func(gs *GroupStatus) { gs.Primary = withReport(gs.Primary, now, steppedDown()) }

	cases := []struct {
		name     string
		step     int
		prepare  func(*GroupStatus)
		sj       StepJob
		want     MoveKind
		wantText string
	}{
		{name: "demotion running", step: 1, prepare: oldPrimaryDown,
			sj: stepJob(1, "p", job.StatusRunning, nil, nil, nil), want: MoveWait},
		{name: "demotion failed", step: 1, prepare: oldPrimaryDown,
			sj: stepJob(1, "p", job.StatusFailed, &finished, nil, result(nil)), want: MoveFail, wantText: "failed: boom"},

		// The job's own measurement is the evidence of the final sync.
		{name: "no result", step: 1, prepare: oldPrimaryDown,
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, nil), want: MoveFail, wantText: "sent no result"},
		{name: "no final sync", step: 1, prepare: oldPrimaryDown,
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, result(nil)), want: MoveFail, wantText: "no final synchronization; the roles are unchanged"},
		{name: "out of sync not measured", step: 1, prepare: oldPrimaryDown,
			sj:   stepJob(1, "p", job.StatusCompleted, &finished, nil, withFS(func(fs *model.HAFinalSync) { fs.OutOfSyncBytes = nil })),
			want: MoveFail, wantText: "did not measure"},
		{name: "blocks left out of sync", step: 1, prepare: oldPrimaryDown,
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, withFS(func(fs *model.HAFinalSync) {
				n := int64(4096)
				fs.OutOfSyncBytes = &n
			})), want: MoveFail, wantText: "4096 bytes out of sync"},
		{name: "link down at the end", step: 1, prepare: oldPrimaryDown,
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, withFS(func(fs *model.HAFinalSync) {
				fs.Connection, fs.Replication = "Connecting", "Off"
			})), want: MoveFail, wantText: "the link Connecting (Off)"},

		{name: "no report since the demotion", step: 1,
			prepare: func(gs *GroupStatus) {
				gs.Primary = withToken(withReport(gs.Primary, now, steppedDown()), new(finished.Add(-time.Second)))
			},
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, result(finalSyncOK())), want: MoveWait},
		{name: "the service still runs", step: 1,
			prepare: func(gs *GroupStatus) { gs.Primary = serving(withReport(gs.Primary, now, steppedDown())) },
			sj:      stepJob(1, "p", job.StatusCompleted, &long, nil, result(finalSyncOK())), want: MoveFail,
			wantText: "the resource Secondary and the service stopped"},
		{name: "still Primary", step: 1,
			prepare: func(gs *GroupStatus) { gs.Primary = withReport(gs.Primary, now, inSyncAs("Primary")) },
			sj:      stepJob(1, "p", job.StatusCompleted, &finished, nil, result(finalSyncOK())), want: MoveWait},
		{name: "stepped down", step: 1, prepare: oldPrimaryDown,
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, result(finalSyncOK())), want: MoveNext},
		{name: "stepped down, the standby fenced", step: 1,
			prepare: func(gs *GroupStatus) { oldPrimaryDown(gs); gs.Standby.Fenced = true },
			sj:      stepJob(1, "p", job.StatusCompleted, &finished, nil, result(finalSyncOK())), want: MoveFail,
			wantText: "fenced and cannot be promoted"},

		{name: "promotion failed", step: 2, prepare: newPrimary(nil),
			sj: stepJob(2, "s", job.StatusFailed, &finished, nil, nil), want: MoveFail, wantText: "switchover step 2 on the primary failed"},
		{name: "new primary serving", step: 2, prepare: newPrimary(nil),
			sj: stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveComplete,
			wantText: "s (10.0.2.10) now serves; repoint clients to it"},
		{name: "new primary serving, with the address to repoint", step: 2,
			prepare: func(gs *GroupStatus) { newPrimary(nil)(gs); gs.ServiceAddress = "10.0.0.100:8000" },
			sj:      stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveComplete,
			wantText: "repoint 10.0.0.100:8000 to it"},
		{name: "service still starting", step: 2,
			prepare: newPrimary(func(r *model.AgentHealthReq) { r.Service.ActiveState = "activating" }),
			sj:      stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "port closed", step: 2,
			prepare: newPrimary(func(r *model.AgentHealthReq) { r.Port.Open = false }),
			sj:      stepJob(2, "s", job.StatusCompleted, &long, nil, nil), want: MoveFail, wantText: "its port open"},
		{name: "health API not asked for", step: 2,
			prepare: newPrimary(func(r *model.AgentHealthReq) { r.HealthAPI = nil }),
			sj:      stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveComplete},
		{name: "health API failing", step: 2,
			prepare: func(gs *GroupStatus) {
				newPrimary(func(r *model.AgentHealthReq) { r.HealthAPI.StatusCode = 503 })(gs)
				gs.Service.HealthPath = "/healthz"
			},
			sj: stepJob(2, "s", job.StatusCompleted, &long, nil, nil), want: MoveFail, wantText: "its health API answering"},
		{name: "not Primary", step: 2,
			prepare: func(gs *GroupStatus) {
				switched(gs)
				gs.Primary = serving(withReport(gs.Primary, now, inSyncAs("Secondary")))
			},
			sj: stepJob(2, "s", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gs := decideGroup(now)
			gs.State = StateSwitching
			if tc.prepare != nil {
				tc.prepare(&gs)
			}
			c := AdvanceContext{Group: gs, Flow: Flow{FlowID: "f", Kind: FlowSwitchover, Step: tc.step}, Step: []StepJob{tc.sj}}
			mv, err := DecideFlow(c, stale, func() string { return "new-job" })
			if err != nil {
				t.Fatalf("DecideFlow: %v", err)
			}
			if mv.Kind != tc.want || !strings.Contains(mv.Message, tc.wantText) {
				t.Fatalf("move = %+v, want kind %d mentioning %q", mv, tc.want, tc.wantText)
			}
			if mv.Unfence {
				t.Error("a switchover lifted a fence")
			}
			if mv.SwapRoles != (mv.Kind == MoveNext) {
				t.Errorf("swap = %v on move %d: the roles switch with the promotion's issue, and then only", mv.SwapRoles, mv.Kind)
			}
			switch mv.Kind {
			case MoveComplete:
				if mv.To != StateDegraded {
					t.Errorf("completes to %s, want degraded until the evaluator sees the new roles", mv.To)
				}
			case MoveNext:
				// The promotion goes to the standby as the group was before
				// the switch.
				var spec model.HAPromoteSpec
				if err := json.Unmarshal(mv.Jobs[0].Spec, &spec); err != nil {
					t.Fatal(err)
				}
				want := model.HAPromoteSpec{FlowID: "f", Step: 2, Resource: "aiha-g1", Device: "/dev/drbd0",
					MountPoint: "/data", ServiceUnit: "ai.service", Peer: model.HAPeerConnected}
				if len(mv.Jobs) != 1 || mv.Jobs[0].SystemID != "s" || mv.Jobs[0].Kind != job.KindHAPromote || spec != want {
					t.Errorf("next = %+v / %+v", mv.Jobs, spec)
				}
			}
		})
	}
}

// healthReq is what a current agent on systemID sends under role: every HA
// job kind, the service up when serve is set, and, on the standby, its view
// of the primary's service.
func (e *flowEnv) healthReq(systemID string, role Role, r *model.HAReplicationStatus, serve bool, token *time.Time) model.AgentHealthReq {
	req := model.AgentHealthReq{CollectedAt: time.Now().UTC(), GroupID: e.gs.GroupID, Role: string(role),
		Hostname: "host-" + systemID, Replication: r, HAReportVersion: model.CurrentHAReportVersion,
		JobKinds: []string{model.JobKindHADemote, model.JobKindHAPromote, model.JobKindHARejoin,
			model.JobKindReplicationSetup, model.JobKindReplicationTeardown},
		Service:       &model.HAUnitCheck{LoadState: "loaded", ActiveState: "inactive", SubState: "dead"},
		ObservedAfter: token}
	if serve {
		req.Service = &model.HAUnitCheck{LoadState: "loaded", ActiveState: "active", SubState: "running"}
		req.Port = &model.HAPortCheck{Address: "127.0.0.1:8000", Open: true}
		req.HealthAPI = &model.HAHTTPCheck{URL: "http://127.0.0.1:8000/healthz", StatusCode: 200}
	}
	if role == RoleStandby {
		req.PeerPort = &model.HAPortCheck{Address: "10.0.1.10:8000", Open: true}
		req.PeerHealthAPI = &model.HAHTTPCheck{URL: "http://10.0.1.10:8000/healthz", StatusCode: 200}
	}
	return req
}

// reportAs has a node report under its role, as a current agent does
// (healthReq), carrying the token of its last answer.
func (e *flowEnv) reportAs(role Role, r *model.HAReplicationStatus, serve bool) {
	e.t.Helper()
	n := e.node(role)
	req := e.healthReq(n.SystemID, role, r, serve, e.tokens[role])
	gs, recorded, err := e.store.Report(e.ctx, n.SystemID, "agent-"+n.SystemID, req,
		func(g GroupStatus) Change { return Assess(g, flowStale) })
	if err != nil || !recorded {
		e.t.Fatalf("report %s: recorded=%v err=%v", role, recorded, err)
	}
	token := gs.Now
	e.tokens[role] = &token
}

// protect brings the group to protected: both nodes report the pair in sync
// and the service up on the primary.
func (e *flowEnv) protect() {
	e.t.Helper()
	if _, err := e.store.pool.Exec(e.ctx, `UPDATE ha_groups SET state = 'syncing' WHERE group_id = $1`, e.gs.GroupID); err != nil {
		e.t.Fatal(err)
	}
	e.reportAs(RoleStandby, inSyncAs("Secondary"), false)
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	if s := e.state(); s != StateProtected {
		e.t.Fatalf("the group is %s, not protected", s)
	}
}

// switched rereads the group once its roles switched, as the agents learn
// from their next answers. Each node's token stays its own.
func (e *flowEnv) switched() {
	e.t.Helper()
	gs, err := e.store.Get(e.ctx, e.gs.GroupID)
	if err != nil {
		e.t.Fatal(err)
	}
	if gs.Primary.SystemID != e.gs.Standby.SystemID {
		e.t.Fatalf("the roles did not switch: primary %s", gs.Primary.SystemID)
	}
	e.gs = gs
	e.tokens[RolePrimary], e.tokens[RoleStandby] = e.tokens[RoleStandby], e.tokens[RolePrimary]
}

// editReport rewrites a node's stored report with expr, a SQL expression of
// the report column, out of the evaluator's sight.
func (e *flowEnv) editReport(role Role, expr string) {
	e.t.Helper()
	if _, err := e.store.pool.Exec(e.ctx, `UPDATE ha_nodes SET report = `+expr+` WHERE system_id = $1`,
		e.node(role).SystemID); err != nil {
		e.t.Fatal(err)
	}
}

var testApproval = model.HAApproval{ApprovedBy: "lead", Reason: "kernel update", IncidentID: "chg-7"}

// The completion condition of switchover, short of the real nodes: the
// primary steps down, the roles switch with the promotion's issue, the new
// primary serves, and the evaluator takes the group back to protected.
func TestSwitchoverMovesTheServiceToTheStandby(t *testing.T) {
	e := newFlowEnv(t)
	e.protect()
	oldP, oldS := e.gs.Primary.SystemID, e.gs.Standby.SystemID
	seq := e.eventSeq()

	gs, flow, err := e.flows.Switchover(e.ctx, e.gs.Name, "cli", testApproval)
	if err != nil {
		t.Fatal(err)
	}
	if gs.State != StateSwitching || flow.Kind != FlowSwitchover || len(flow.Jobs) != 1 || flow.Jobs[0].SystemID != oldP {
		t.Fatalf("started %s on %+v, group %s", flow.Kind, flow.Jobs, gs.State)
	}
	demote, _, err := job.NewPGStore(e.store.pool).Get(e.ctx, flow.Jobs[0].JobID)
	if err != nil {
		t.Fatal(err)
	}
	var dspec model.HADemoteSpec
	if err := json.Unmarshal(demote.Spec, &dspec); err != nil {
		t.Fatal(err)
	}
	if demote.Kind != job.KindHADemote || dspec.FinalSyncTimeoutSec != 120 || dspec.Step != 1 || dspec.FlowID != flow.FlowID {
		t.Fatalf("demotion %s %+v", demote.Kind, dspec)
	}
	var from, to, approvedBy, reason, incident string
	var loss, fenced bool
	if err := e.store.pool.QueryRow(e.ctx, `
SELECT from_primary, to_primary, approved_by, reason, incident_id, data_loss_accepted, fenced_system_id IS NOT NULL
  FROM ha_transitions WHERE flow_id = $1 AND kind = 'switchover'`, flow.FlowID).Scan(
		&from, &to, &approvedBy, &reason, &incident, &loss, &fenced); err != nil {
		t.Fatal(err)
	}
	if from != oldP || to != oldS || approvedBy != "lead" || reason != "kernel update" || incident != "chg-7" || loss || fenced {
		t.Errorf("record = %s %s %s %s %s %v %v", from, to, approvedBy, reason, incident, loss, fenced)
	}

	// The primary steps down. Its first report after the job was measured
	// before it ended; the second bears it out.
	e.runJob(RolePrimary, demote.JobID, job.OutcomeCompleted,
		model.ReplicationJobResult{Role: "Secondary", Disk: "UpToDate", FinalSync: finalSyncOK()})
	e.reportAs(RolePrimary, steppedDown(), false)
	e.advance()
	if f := e.latest(); f.Step != 1 {
		t.Fatalf("moved on from a report measured before the demotion ended: step %d", f.Step)
	}
	e.reportAs(RolePrimary, steppedDown(), false)
	e.advance()

	e.switched()
	f := e.latest()
	if f.Step != 2 || len(f.Jobs) != 2 || f.Jobs[1].SystemID != oldS || e.state() != StateSwitching {
		t.Fatalf("after the demotion: %+v, group %s", f, e.state())
	}
	promote, _, err := job.NewPGStore(e.store.pool).Get(e.ctx, f.Jobs[1].JobID)
	if err != nil {
		t.Fatal(err)
	}
	if promote.Kind != job.KindHAPromote {
		t.Fatalf("step 2 is a %s job", promote.Kind)
	}

	// The new primary is promoted and serves.
	e.runJob(RolePrimary, promote.JobID, job.OutcomeCompleted, model.ReplicationJobResult{Role: "Primary", Disk: "UpToDate"})
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	e.advance()
	f = e.latest()
	if f.Status != FlowCompleted || !strings.Contains(f.Message, oldS+" (10.0.2.10) now serves; repoint clients to it") {
		t.Fatalf("flow = %s %q", f.Status, f.Message)
	}
	if s := e.state(); s != StateDegraded {
		t.Fatalf("the group is %s after the switch, want degraded", s)
	}
	want := []string{
		EventFlowStarted + ":switchover", EventStateChanged + ":switching", EventRoleChanged + ":" + oldS,
		EventFlowEnded + ":completed", EventStateChanged + ":degraded",
	}
	if story := e.story(seq); !slices.Equal(story, want) {
		t.Errorf("events = %v, want %v", story, want)
	}

	// The evaluator sees the pair in sync under the new roles.
	e.reportAs(RoleStandby, inSyncAs("Secondary"), false)
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	if s := e.state(); s != StateProtected {
		t.Errorf("the group is %s once both report under the new roles, want protected", s)
	}
}

// With each recorded report moving its flow on, a switchover runs on its nodes'
// reports alone, every answer carrying the role that follows from it: no round
// of the evaluator is needed. The reports are the two an agent sends at once
// after a job's result.
func TestASwitchoverMovesOnFromReportsAlone(t *testing.T) {
	e := newFlowEnv(t)
	e.protect()
	oldP, oldS := e.gs.Primary.SystemID, e.gs.Standby.SystemID
	svc := NewService(e.store, nil, func(ctx context.Context, groupID string) {
		if err := e.flows.AdvanceGroup(ctx, groupID); err != nil {
			t.Errorf("move on: %v", err)
		}
	}, Timings{ReportInterval: 30 * time.Second, StaleAfter: flowStale}, nil)
	tokens := map[string]*time.Time{oldP: e.tokens[RolePrimary], oldS: e.tokens[RoleStandby]}
	// report sends one report as systemID's agent would and returns the role
	// the answer gives it, keeping the answer's token for the next report.
	report := func(systemID string, role Role, r *model.HAReplicationStatus, serve bool) Role {
		t.Helper()
		resp, err := svc.Report(e.ctx, systemID, "agent-"+systemID, e.healthReq(systemID, role, r, serve, tokens[systemID]))
		if err != nil {
			t.Fatalf("report from %s: %v", systemID, err)
		}
		if resp.Assignment == nil || resp.ObserveToken == nil {
			t.Fatalf("answer to %s = %+v", systemID, resp)
		}
		tokens[systemID] = resp.ObserveToken
		return Role(resp.Assignment.Role)
	}

	_, flow, err := e.flows.Switchover(e.ctx, e.gs.Name, "cli", testApproval)
	if err != nil {
		t.Fatal(err)
	}
	e.runJob(RolePrimary, flow.Jobs[0].JobID, job.OutcomeCompleted,
		model.ReplicationJobResult{Role: "Secondary", Disk: "UpToDate", FinalSync: finalSyncOK()})
	if role := report(oldP, RolePrimary, steppedDown(), false); role != RolePrimary || e.latest().Step != 1 {
		t.Fatalf("moved on from a report measured before the demotion ended: role %s, step %d", role, e.latest().Step)
	}
	if role := report(oldP, RolePrimary, steppedDown(), false); role != RoleStandby {
		t.Fatalf("the report that bore the demotion out was answered as %s, want standby", role)
	}
	f := e.latest()
	if f.Step != 2 || len(f.Jobs) != 2 || f.Jobs[1].SystemID != oldS {
		t.Fatalf("after the demotion: %+v", f)
	}

	e.switched()
	e.runJob(RolePrimary, f.Jobs[1].JobID, job.OutcomeCompleted, model.ReplicationJobResult{Role: "Primary", Disk: "UpToDate"})
	// The new primary's agent still holds the standby's assignment: its
	// first report is not recorded, and the answer gives it the new role.
	if role := report(oldS, RoleStandby, inSyncAs("Primary"), true); role != RolePrimary || e.latest().Status != FlowRunning {
		t.Fatalf("after a report under the old role: role %s, flow %s", role, e.latest().Status)
	}
	report(oldS, RolePrimary, inSyncAs("Primary"), true)
	if f := e.latest(); f.Status != FlowCompleted {
		t.Fatalf("flow = %s %q", f.Status, f.Message)
	}
	if s := e.state(); s != StateDegraded {
		t.Errorf("the group is %s after the switch, want degraded", s)
	}
}

// A demotion that gives up leaves the roles as they were and the group in
// error, with nothing promoted.
func TestAFailedDemotionSwitchesNothing(t *testing.T) {
	e := newFlowEnv(t)
	e.protect()
	_, flow, err := e.flows.Switchover(e.ctx, e.gs.Name, "cli", testApproval)
	if err != nil {
		t.Fatal(err)
	}
	fs := finalSyncOK()
	n := int64(4096)
	fs.OutOfSyncBytes = &n
	e.runJob(RolePrimary, flow.Jobs[0].JobID, job.OutcomeFailed, model.ReplicationJobResult{FinalSync: fs})
	e.advance()

	f := e.latest()
	if f.Status != FlowFailed || len(f.Jobs) != 1 {
		t.Fatalf("flow = %s with %d jobs", f.Status, len(f.Jobs))
	}
	gs, err := e.store.Get(e.ctx, e.gs.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	if gs.State != StateError || gs.Primary.SystemID != e.gs.Primary.SystemID {
		t.Fatalf("group %s, primary %s", gs.State, gs.Primary.SystemID)
	}
}

func TestSwitchoverStartRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*flowEnv)
		appr    model.HAApproval
		want    error
		text    string
	}{
		{name: "no approver", prepare: func(*flowEnv) {}, appr: model.HAApproval{Reason: "x"},
			want: ErrInvalidRequest, text: "who approved"},
		{name: "not protected", appr: testApproval, want: ErrWrongState, text: "starts from protected",
			prepare: func(e *flowEnv) {
				if _, err := e.store.pool.Exec(e.ctx, `UPDATE ha_groups SET state = 'degraded' WHERE group_id = $1`,
					e.gs.GroupID); err != nil {
					e.t.Fatal(err)
				}
			}},
		// The evaluator takes a group out of protected on such a report; the
		// switch checks for itself all the same. The stored report is edited
		// so that the evaluator does not see it.
		{name: "blocks out of sync", appr: testApproval, want: ErrWrongState, text: "4096 bytes out of sync",
			prepare: func(e *flowEnv) {
				e.editReport(RoleStandby, `jsonb_set(report, '{replication,outOfSyncBytes}', '4096')`)
			}},
		{name: "out of sync not measured", appr: testApproval, want: ErrWrongState, text: "does not report how much",
			prepare: func(e *flowEnv) { e.editReport(RolePrimary, `report #- '{replication,outOfSyncBytes}'`) }},
		{name: "link resynchronizing", appr: testApproval, want: ErrWrongState, text: "the link Connected (SyncSource)",
			prepare: func(e *flowEnv) {
				e.editReport(RolePrimary, `jsonb_set(report, '{replication,sync}', '"SyncSource"')`)
			}},
		{name: "a fenced node", appr: testApproval, want: ErrWrongState, text: "is fenced",
			prepare: func(e *flowEnv) {
				if _, err := e.store.pool.Exec(e.ctx, `
UPDATE ha_nodes SET fenced = true, fenced_by_flow = 'earlier' WHERE system_id = $1`, e.gs.Standby.SystemID); err != nil {
					e.t.Fatal(err)
				}
			}},
		// Found out only after the demotion, the service would stay stopped.
		{name: "the standby cannot promote", appr: testApproval, want: ErrAgentOutdated, text: "does not run ha-promote jobs",
			prepare: func(e *flowEnv) {
				e.editReport(RoleStandby, `jsonb_set(report, '{jobKinds}', '["replication-setup","replication-teardown"]')`)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFlowEnv(t)
			e.protect()
			tc.prepare(e)
			_, _, err := e.flows.Switchover(e.ctx, e.gs.Name, "cli", tc.appr)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("err = %v, want %v about %q", err, tc.want, tc.text)
			}
			var flows int
			if err := e.store.pool.QueryRow(e.ctx, `SELECT count(*) FROM ha_flows WHERE group_id = $1`,
				e.gs.GroupID).Scan(&flows); err != nil {
				t.Fatal(err)
			}
			if flows != 0 {
				t.Errorf("a refused switchover left %d flow(s)", flows)
			}
		})
	}
}

// A standby that becomes Primary while the primary steps down stops the
// switch in the report's transaction.
func TestAStandbyPrimaryDuringTheDemotionStopsTheSwitch(t *testing.T) {
	e := newFlowEnv(t)
	e.protect()
	_, flow, err := e.flows.Switchover(e.ctx, e.gs.Name, "cli", testApproval)
	if err != nil {
		t.Fatal(err)
	}
	e.reportAs(RoleStandby, inSyncAs("Primary"), false)
	f := e.latest()
	if f.Status != FlowFailed || !strings.Contains(f.Message, "reports itself Primary") {
		t.Fatalf("flow = %s %q", f.Status, f.Message)
	}
	if s := e.jobStatus(flow.Jobs[0].JobID); s != job.StatusFailed {
		t.Errorf("the demotion that had not started is %s", s)
	}
}
