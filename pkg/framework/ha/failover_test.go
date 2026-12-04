package ha

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/api/rest/model"
	"github.com/cloud-barista/ai-ha/pkg/framework/job"
)

// isolatedAs is a node's replication state with its peer gone: its disk up
// to date, the link down and the peer unknown.
func isolatedAs(role string) *model.HAReplicationStatus {
	return &model.HAReplicationStatus{Role: role, PeerRole: "Unknown", Connection: "Connecting",
		Disk: "UpToDate", PeerDisk: "DUnknown"}
}

func TestDecidePromotionsBesideAStoppedPeer(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	finished := now.Add(-30 * time.Second)
	long := now.Add(-5 * time.Minute)
	stale := 90 * time.Second
	// promoted has the node the step runs on report Primary and serving.
	promoted := func(role Role, edit func(*model.AgentHealthReq)) func(*GroupStatus) {
		return func(gs *GroupStatus) {
			n := &gs.Standby
			if role == RolePrimary {
				n = &gs.Primary
			}
			*n = serving(withReport(*n, now, isolatedAs("Primary")))
			if edit != nil {
				edit(n.Report)
			}
		}
	}

	cases := []struct {
		name     string
		kind     FlowKind
		prepare  func(*GroupStatus)
		sj       StepJob
		want     MoveKind
		wantText string
	}{
		{name: "failover: promotion running", kind: FlowFailover, prepare: promoted(RoleStandby, nil),
			sj: stepJob(1, "s", job.StatusRunning, nil, nil, nil), want: MoveWait},
		{name: "failover: promotion failed", kind: FlowFailover, prepare: promoted(RoleStandby, nil),
			sj: stepJob(1, "s", job.StatusFailed, &finished, nil, nil), want: MoveFail,
			wantText: "failover step 1 on the standby failed: boom"},
		{name: "failover: the standby serves", kind: FlowFailover, prepare: promoted(RoleStandby, nil),
			sj: stepJob(1, "s", job.StatusCompleted, &finished, nil, nil), want: MoveComplete,
			wantText: "s (10.0.2.10) now serves; repoint clients to it"},
		{name: "failover: measured before the promotion ended", kind: FlowFailover,
			prepare: func(gs *GroupStatus) {
				promoted(RoleStandby, nil)(gs)
				gs.Standby = withToken(gs.Standby, new(finished.Add(-time.Second)))
			},
			sj: stepJob(1, "s", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "failover: the service still starting", kind: FlowFailover,
			prepare: promoted(RoleStandby, func(r *model.AgentHealthReq) { r.Service.ActiveState = "activating" }),
			sj:      stepJob(1, "s", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
		{name: "failover: never serving", kind: FlowFailover,
			prepare: promoted(RoleStandby, func(r *model.AgentHealthReq) { r.Port.Open = false }),
			sj:      stepJob(1, "s", job.StatusCompleted, &long, nil, nil), want: MoveFail, wantText: "its port open"},
		{name: "failover: the health API failing", kind: FlowFailover,
			prepare: func(gs *GroupStatus) {
				promoted(RoleStandby, func(r *model.AgentHealthReq) { r.HealthAPI.StatusCode = 503 })(gs)
				gs.Service.HealthPath = "/healthz"
			},
			sj: stepJob(1, "s", job.StatusCompleted, &long, nil, nil), want: MoveFail, wantText: "its health API answering"},
		{name: "failover: still Secondary", kind: FlowFailover,
			prepare: func(gs *GroupStatus) { gs.Standby = serving(withReport(gs.Standby, now, isolatedAs("Secondary"))) },
			sj:      stepJob(1, "s", job.StatusCompleted, &finished, nil, nil), want: MoveWait},

		{name: "resume: promotion failed", kind: FlowResume, prepare: promoted(RolePrimary, nil),
			sj: stepJob(1, "p", job.StatusFailed, &finished, nil, nil), want: MoveFail,
			wantText: "resume step 1 on the primary failed: boom"},
		{name: "resume: the primary serves again", kind: FlowResume, prepare: promoted(RolePrimary, nil),
			sj: stepJob(1, "p", job.StatusCompleted, &finished, nil, nil), want: MoveComplete,
			wantText: "p (10.0.1.10) serves again"},
		{name: "resume: not yet borne out", kind: FlowResume,
			prepare: func(gs *GroupStatus) { gs.Primary = withReport(gs.Primary, now, isolatedAs("Secondary")) },
			sj:      stepJob(1, "p", job.StatusCompleted, &finished, nil, nil), want: MoveWait},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gs := decideGroup(now)
			gs.State = StateSwitching
			tc.prepare(&gs)
			c := AdvanceContext{Group: gs, Flow: Flow{FlowID: "f", Kind: tc.kind, Step: 1}, Step: []StepJob{tc.sj}}
			mv, err := DecideFlow(c, stale, func() string { return "new-job" })
			if err != nil {
				t.Fatalf("DecideFlow: %v", err)
			}
			if mv.Kind != tc.want || !strings.Contains(mv.Message, tc.wantText) {
				t.Fatalf("move = %+v, want kind %d mentioning %q", mv, tc.want, tc.wantText)
			}
			if mv.Unfence || len(mv.Jobs) > 0 {
				t.Errorf("move = %+v: one step, and no fence lifted", mv)
			}
			// Only a failover that completes switches the roles; a resume
			// never does.
			if want := tc.kind == FlowFailover && mv.Kind == MoveComplete; mv.SwapRoles != want {
				t.Errorf("swap = %v on %s move %d", mv.SwapRoles, tc.kind, mv.Kind)
			}
			if mv.Kind == MoveComplete && mv.To != StateDegraded {
				t.Errorf("completes to %s, want degraded", mv.To)
			}
		})
	}
}

var testFence = FailoverOptions{Fenced: StopRecord{Instance: "i-0abc", Method: FenceStop}, AcceptDataLoss: true}

// silence ages a node's last report and its last contact to ago, as if its
// agent had stopped then.
func (e *flowEnv) silence(role Role, ago time.Duration) {
	e.t.Helper()
	if _, err := e.store.pool.Exec(e.ctx, `
UPDATE ha_nodes SET report_received_at = now() - $2 * interval '1 second',
                    last_contact_at = now() - $2 * interval '1 second'
 WHERE system_id = $1`, e.node(role).SystemID, int(ago.Seconds())); err != nil {
		e.t.Fatal(err)
	}
}

// setState moves the group to s, out of the evaluator's sight.
func (e *flowEnv) setState(s State) {
	e.t.Helper()
	if _, err := e.store.pool.Exec(e.ctx, `UPDATE ha_groups SET state = $2 WHERE group_id = $1`, e.gs.GroupID, string(s)); err != nil {
		e.t.Fatal(err)
	}
}

// losePrimary takes a protected group to failover_pending the way a
// primary's power cut does: the primary falls silent, the evaluator moves
// the group on, and the standby goes on reporting with the link down.
func (e *flowEnv) losePrimary() {
	e.t.Helper()
	e.silence(RolePrimary, 5*time.Minute)
	e.setState(StateFailoverPending)
	e.reportAs(RoleStandby, isolatedAs("Secondary"), false)
	if s := e.state(); s != StateFailoverPending {
		e.t.Fatalf("the group is %s, not failover_pending", s)
	}
}

// contactUnassigned has a node's agent report with no assignment, as one
// that just restarted does: it is not recorded, but it is the node's contact.
func (e *flowEnv) contactUnassigned(role Role) {
	e.t.Helper()
	n := e.node(role)
	_, recorded, err := e.store.Report(e.ctx, n.SystemID, "agent-"+n.SystemID,
		model.AgentHealthReq{CollectedAt: time.Now().UTC(), Hostname: "host-" + n.SystemID},
		func(g GroupStatus) Change { return Assess(g, flowStale) })
	if err != nil || recorded {
		e.t.Fatalf("report with no assignment from %s: recorded=%v err=%v", role, recorded, err)
	}
}

// promoteOK runs a promotion job on role's node and has the node bear it out
// with the two reports an agent sends after a result, the service up.
func (e *flowEnv) promoteOK(role Role, jobID string) {
	e.t.Helper()
	e.runJob(role, jobID, job.OutcomeCompleted, model.ReplicationJobResult{Role: "Primary", Disk: "UpToDate"})
	e.reportAs(role, isolatedAs("Primary"), true)
	e.reportAs(role, isolatedAs("Primary"), true)
	e.advance()
}

func (e *flowEnv) promoteSpecOf(jobID string) model.HAPromoteSpec {
	e.t.Helper()
	j, _, err := job.NewPGStore(e.store.pool).Get(e.ctx, jobID)
	if err != nil {
		e.t.Fatal(err)
	}
	var spec model.HAPromoteSpec
	if j.Kind != job.KindHAPromote || json.Unmarshal(j.Spec, &spec) != nil {
		e.t.Fatalf("job %s is a %s job with spec %s", jobID, j.Kind, j.Spec)
	}
	return spec
}

// transitionRecord is a flow's ha_transitions row, the parts a test checks.
type transitionRecord struct {
	from, to, approvedBy, fenced, instance, method string
	confirmed                                      bool
	loss                                           bool
	lastSync                                       *time.Time
}

func (e *flowEnv) transitionOf(flowID string) transitionRecord {
	e.t.Helper()
	var r transitionRecord
	var fenced, instance, method *string
	if err := e.store.pool.QueryRow(e.ctx, `
SELECT from_primary, to_primary, approved_by, fenced_system_id, fenced_instance, fence_method,
       fence_confirmed_at IS NOT NULL, data_loss_accepted, last_sync_confirmed_at
  FROM ha_transitions WHERE flow_id = $1`, flowID).Scan(
		&r.from, &r.to, &r.approvedBy, &fenced, &instance, &method, &r.confirmed, &r.loss, &r.lastSync); err != nil {
		e.t.Fatal(err)
	}
	r.fenced, r.instance, r.method, r.lastSync = deref(fenced), deref(instance), deref(method), utc(r.lastSync)
	return r
}

func (e *flowEnv) group() GroupStatus {
	e.t.Helper()
	gs, err := e.store.Get(e.ctx, e.gs.GroupID)
	if err != nil {
		e.t.Fatal(err)
	}
	return gs
}

// The completion condition of failover, short of the real nodes: the
// primary is fenced as the failover starts, the standby is promoted beside
// it, and the roles switch once it serves, leaving the old primary the
// fenced standby.
func TestFailoverPromotesTheStandby(t *testing.T) {
	e := newFlowEnv(t)
	e.protect()
	oldP, oldS := e.gs.Primary.SystemID, e.gs.Standby.SystemID
	lastSync := e.group().LastSyncConfirmedAt
	if lastSync == nil {
		t.Fatal("no sync observed while protected")
	}
	e.losePrimary()
	seq := e.eventSeq()

	gs, flow, err := e.flows.Failover(e.ctx, e.gs.Name, "cli", testApproval, testFence)
	if err != nil {
		t.Fatal(err)
	}
	if gs.State != StateSwitching || flow.Kind != FlowFailover || flow.Stopped != oldP ||
		len(flow.Jobs) != 1 || flow.Jobs[0].SystemID != oldS {
		t.Fatalf("started %s relying on %q stopped, jobs %+v, group %s", flow.Kind, flow.Stopped, flow.Jobs, gs.State)
	}
	want := model.HAPromoteSpec{FlowID: flow.FlowID, Step: 1, Resource: e.gs.Resource.Name, Device: "/dev/drbd0",
		MountPoint: "/data", ServiceUnit: "ai.service", Peer: model.HAPeerFenced}
	if spec := e.promoteSpecOf(flow.Jobs[0].JobID); spec != want {
		t.Errorf("promotion = %+v, want %+v", spec, want)
	}
	if p := e.group().Primary; !p.Fenced || p.FencedByFlow != flow.FlowID {
		t.Errorf("primary fenced=%v by %q", p.Fenced, p.FencedByFlow)
	}
	rec := e.transitionOf(flow.FlowID)
	if rec.from != oldP || rec.to != oldS || rec.approvedBy != "lead" || rec.fenced != oldP || rec.instance != "i-0abc" ||
		rec.method != "stop" || !rec.confirmed || !rec.loss || rec.lastSync == nil || !rec.lastSync.Equal(*lastSync) {
		t.Errorf("record = %+v, want the fence, the loss accepted and the last sync %s", rec, lastSync)
	}
	if story, want := e.story(seq), []string{EventFlowStarted + ":failover", EventNodeFenced + ":" + oldP,
		EventStateChanged + ":switching"}; !slices.Equal(story, want) {
		t.Errorf("events = %v, want %v", story, want)
	}

	// The standby's first report after the job was measured before it
	// ended; the second bears it out.
	seq = e.eventSeq()
	e.runJob(RoleStandby, flow.Jobs[0].JobID, job.OutcomeCompleted, model.ReplicationJobResult{Role: "Primary", Disk: "UpToDate"})
	e.reportAs(RoleStandby, isolatedAs("Primary"), true)
	e.advance()
	if f := e.latest(); f.Status != FlowRunning {
		t.Fatalf("moved on from a report measured before the promotion ended: %s", f.Status)
	}
	e.reportAs(RoleStandby, isolatedAs("Primary"), true)
	e.advance()

	f := e.latest()
	if f.Status != FlowCompleted || !strings.Contains(f.Message, oldS+" (10.0.2.10) now serves; repoint clients to it") {
		t.Fatalf("flow = %s %q", f.Status, f.Message)
	}
	gs = e.group()
	if gs.State != StateDegraded || gs.Primary.SystemID != oldS || gs.Standby.SystemID != oldP ||
		!gs.Standby.Fenced || gs.Standby.FencedByFlow != flow.FlowID || gs.Primary.Fenced {
		t.Fatalf("after: %s, primary %s, standby %s fenced=%v by %q", gs.State, gs.Primary.SystemID,
			gs.Standby.SystemID, gs.Standby.Fenced, gs.Standby.FencedByFlow)
	}
	if story, want := e.story(seq), []string{EventRoleChanged + ":" + oldS, EventFlowEnded + ":completed",
		EventStateChanged + ":degraded"}; !slices.Equal(story, want) {
		t.Errorf("events = %v, want %v", story, want)
	}

	// The evaluator keeps a group with a fenced node out of protected.
	e.switched()
	e.reportAs(RolePrimary, isolatedAs("Primary"), true)
	if s := e.state(); s != StateDegraded {
		t.Errorf("the group is %s with its standby fenced, want degraded", s)
	}
}

func TestFailoverStartRefusals(t *testing.T) {
	setContact := func(role Role) func(*flowEnv) {
		return func(e *flowEnv) {
			if _, err := e.store.pool.Exec(e.ctx, `UPDATE ha_nodes SET last_contact_at = now() - interval '12 seconds'
 WHERE system_id = $1`, e.node(role).SystemID); err != nil {
				e.t.Fatal(err)
			}
		}
	}
	standbyReplication := func(field, value string) func(*flowEnv) {
		return func(e *flowEnv) {
			e.editReport(RoleStandby, `jsonb_set(report, '{replication,`+field+`}', '"`+value+`"')`)
		}
	}
	opts := func(edit func(*FailoverOptions)) FailoverOptions {
		o := testFence
		edit(&o)
		return o
	}
	for _, tc := range []struct {
		name    string
		prepare func(*flowEnv)
		appr    model.HAApproval
		opts    FailoverOptions
		want    error
		text    string
	}{
		{name: "no approver", appr: model.HAApproval{Reason: "x"}, opts: testFence,
			want: ErrInvalidRequest, text: "who approved"},
		{name: "no fenced instance", opts: opts(func(o *FailoverOptions) { o.Fenced.Instance = " " }),
			want: ErrInvalidRequest, text: "--fenced-instance"},
		{name: "no fence method", opts: opts(func(o *FailoverOptions) { o.Fenced.Method = "reboot" }),
			want: ErrInvalidRequest, text: "--fence-method stop or terminate"},
		{name: "no data loss accepted", opts: opts(func(o *FailoverOptions) { o.AcceptDataLoss = false }),
			want: ErrInvalidRequest, text: "--accept-data-loss"},
		{name: "not failover_pending", opts: testFence, want: ErrWrongState, text: "failover starts from failover_pending",
			prepare: func(e *flowEnv) { e.setState(StateDegraded) }},
		{name: "the primary's contact is fresh", opts: testFence, prepare: setContact(RolePrimary),
			want: ErrNodeNotStopped, text: "the primary (sys-p-"},
		// A restarted agent reports first under no assignment: not recorded,
		// but contact all the same.
		{name: "the primary reported with no assignment", opts: testFence,
			prepare: func(e *flowEnv) { e.contactUnassigned(RolePrimary) },
			want:    ErrNodeNotStopped, text: "contacted the framework 0s ago; stop it and wait until that is older than 1m30s"},
		{name: "the standby sees the link up", opts: testFence, prepare: standbyReplication("connection", "Connected"),
			want: ErrNodeNotStopped, text: "reports the link to the primary connected"},
		{name: "the standby Outdated", opts: testFence, prepare: standbyReplication("disk", "Outdated"),
			want: ErrWrongState, text: "reports its disk Outdated, not UpToDate"},
		{name: "the standby Inconsistent", opts: testFence, prepare: standbyReplication("disk", "Inconsistent"),
			want: ErrWrongState, text: "reports its disk Inconsistent"},
		{name: "the standby Primary", opts: testFence, prepare: standbyReplication("role", "Primary"),
			want: ErrWrongState, text: "reports itself Primary, not Secondary"},
		{name: "the standby sees its peer Primary", opts: testFence, prepare: standbyReplication("peerRole", "Primary"),
			want: ErrWrongState, text: "reports its peer Primary"},
		{name: "the standby fenced", opts: testFence, want: ErrWrongState, text: "is fenced",
			prepare: func(e *flowEnv) {
				if _, err := e.store.pool.Exec(e.ctx, `
UPDATE ha_nodes SET fenced = true, fenced_by_flow = 'earlier' WHERE system_id = $1`, e.gs.Standby.SystemID); err != nil {
					e.t.Fatal(err)
				}
			}},
		{name: "the standby cannot promote", opts: testFence, want: ErrAgentOutdated, text: "does not run ha-promote jobs",
			prepare: func(e *flowEnv) {
				e.editReport(RoleStandby, `jsonb_set(report, '{jobKinds}', '["replication-setup"]')`)
			}},
		{name: "the standby silent", opts: testFence, want: ErrNodeSilent, text: "the standby (sys-s-",
			prepare: func(e *flowEnv) { e.silence(RoleStandby, 5*time.Minute) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFlowEnv(t)
			e.protect()
			e.losePrimary()
			if tc.prepare != nil {
				tc.prepare(e)
			}
			appr := tc.appr
			if appr == (model.HAApproval{}) {
				appr = testApproval
			}
			_, _, err := e.flows.Failover(e.ctx, e.gs.Name, "cli", appr, tc.opts)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("err = %v, want %v about %q", err, tc.want, tc.text)
			}
			var flows int
			if err := e.store.pool.QueryRow(e.ctx, `SELECT count(*) FROM ha_flows WHERE group_id = $1`,
				e.gs.GroupID).Scan(&flows); err != nil {
				t.Fatal(err)
			}
			if p := e.group().Primary; flows != 0 || p.Fenced {
				t.Errorf("a refused failover left %d flow(s), the primary fenced=%v", flows, p.Fenced)
			}
		})
	}
}

// After a failover from A to B, A is the fenced standby. B failing in turn
// cannot be failed over to A: A does not hold what B wrote.
func TestAFailoverIsRefusedTowardAFencedNode(t *testing.T) {
	e := newFlowEnv(t)
	e.protect()
	e.losePrimary()
	_, flow, err := e.flows.Failover(e.ctx, e.gs.Name, "cli", testApproval, testFence)
	if err != nil {
		t.Fatal(err)
	}
	e.promoteOK(RoleStandby, flow.Jobs[0].JobID)
	if f := e.latest(); f.Status != FlowCompleted {
		t.Fatalf("flow = %s %q", f.Status, f.Message)
	}
	e.switched()

	// A comes back with no service; then B is lost.
	e.reportAs(RoleStandby, isolatedAs("Secondary"), false)
	e.silence(RolePrimary, 5*time.Minute)
	e.setState(StateFailoverPending)
	_, _, err = e.flows.Failover(e.ctx, e.gs.Name, "cli", testApproval,
		FailoverOptions{Fenced: StopRecord{Instance: "i-0b", Method: FenceStop}, AcceptDataLoss: true})
	if !errors.Is(err, ErrWrongState) || !strings.Contains(err.Error(), "is fenced") {
		t.Fatalf("err = %v, want a refusal of the fenced standby", err)
	}
}

// What contradicts a failover stops it in the report's transaction: the
// fenced primary reporting at all, or the standby seeing the link up. The
// standby Primary on its way to serving does not.
func TestFailoverConflicts(t *testing.T) {
	start := func(t *testing.T) (*flowEnv, Flow) {
		e := newFlowEnv(t)
		e.protect()
		e.losePrimary()
		_, flow, err := e.flows.Failover(e.ctx, e.gs.Name, "cli", testApproval, testFence)
		if err != nil {
			t.Fatal(err)
		}
		return e, flow
	}
	stopped := func(t *testing.T, e *flowEnv, flow Flow, text string) {
		t.Helper()
		f := e.latest()
		if f.Status != FlowFailed || !strings.Contains(f.Message, text) {
			t.Fatalf("flow = %s %q, want it stopped mentioning %q", f.Status, f.Message, text)
		}
		gs := e.group()
		if gs.State != StateError || !gs.Primary.Fenced || gs.Primary.SystemID != e.gs.Primary.SystemID {
			t.Errorf("group %s, primary %s fenced=%v", gs.State, gs.Primary.SystemID, gs.Primary.Fenced)
		}
		if s := e.jobStatus(flow.Jobs[0].JobID); s != job.StatusFailed {
			t.Errorf("the promotion that had not started is %s", s)
		}
	}

	t.Run("the fenced primary reports with no assignment", func(t *testing.T) {
		e, flow := start(t)
		e.contactUnassigned(RolePrimary)
		stopped(t, e, flow, "recorded as stopped, reported to the framework")
	})
	t.Run("the fenced primary reports under its role", func(t *testing.T) {
		e, flow := start(t)
		e.reportAs(RolePrimary, isolatedAs("Primary"), true)
		stopped(t, e, flow, "recorded as stopped, reported to the framework")
	})
	t.Run("the standby sees the link up", func(t *testing.T) {
		e, flow := start(t)
		e.reportAs(RoleStandby, steppedDown(), false)
		stopped(t, e, flow, "reports the link connected to a peer recorded as stopped")
	})
	t.Run("the standby Primary on its way", func(t *testing.T) {
		e, flow := start(t)
		e.reportAs(RoleStandby, isolatedAs("Primary"), true)
		if f := e.latest(); f.Status != FlowRunning {
			t.Fatalf("flow = %s %q: a standby becoming Primary is the failover's own step", f.Status, f.Message)
		}
		_ = flow
	})
}

// A failover whose promotion failed is asked again from where it left the
// group: the same standby, the primary still fenced by the first failover, and
// the standby seen after the failed job, Primary or not. Asked again, it keeps
// the first fence and records its own approval.
func TestAFailedFailoverIsAskedAgain(t *testing.T) {
	e := newFlowEnv(t)
	e.protect()
	oldP, oldS := e.gs.Primary.SystemID, e.gs.Standby.SystemID
	e.losePrimary()
	_, first, err := e.flows.Failover(e.ctx, e.gs.Name, "cli", testApproval, testFence)
	if err != nil {
		t.Fatal(err)
	}
	// The standby became Primary, but the service would not start.
	fail := func(jobID string) {
		t.Helper()
		e.runJob(RoleStandby, jobID, job.OutcomeFailed, model.ReplicationJobResult{Role: "Primary", Disk: "UpToDate"})
		e.advance()
		if f := e.latest(); f.Status != FlowFailed || e.state() != StateError {
			t.Fatalf("flow = %s, group %s", f.Status, e.state())
		}
	}
	fail(first.Jobs[0].JobID)
	if gs := e.group(); gs.Primary.SystemID != oldP || !gs.Primary.Fenced || gs.Primary.FencedByFlow != first.FlowID {
		t.Fatalf("after the failure: primary %s fenced=%v by %q", gs.Primary.SystemID, gs.Primary.Fenced, gs.Primary.FencedByFlow)
	}

	// Not before the standby is seen after the job: its first report was
	// measured under an answer from before the job ended.
	for range 2 {
		_, _, err = e.flows.Failover(e.ctx, e.gs.Name, "cli", testApproval, testFence)
		if !errors.Is(err, ErrNodeSilent) || !strings.Contains(err.Error(), "measured after job "+first.Jobs[0].JobID+" ended") {
			t.Fatalf("err = %v", err)
		}
		e.reportAs(RoleStandby, isolatedAs("Primary"), false)
	}
	// The standby Primary blocks an acknowledgement: asking again is the
	// way on.
	if _, err := e.flows.Acknowledge(e.ctx, e.gs.Name, "op"); !errors.Is(err, ErrRolesDisagree) {
		t.Fatalf("acknowledge: %v", err)
	}
	other := testFence
	other.Fenced.Instance = "i-0other"
	if _, _, err := e.flows.Failover(e.ctx, e.gs.Name, "cli", testApproval, other); !errors.Is(err, ErrInvalidRequest) ||
		!strings.Contains(err.Error(), "as instance i-0abc, not i-0other") {
		t.Fatalf("another instance: %v", err)
	}
	noLoss := testFence
	noLoss.AcceptDataLoss = false
	if _, _, err := e.flows.Failover(e.ctx, e.gs.Name, "cli", testApproval, noLoss); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("without the loss accepted: %v", err)
	}

	seq := e.eventSeq()
	gs, again, err := e.flows.Failover(e.ctx, e.gs.Name, "cli", model.HAApproval{ApprovedBy: "second"}, testFence)
	if err != nil {
		t.Fatal(err)
	}
	if gs.State != StateSwitching || again.Stopped != oldP || again.Jobs[0].SystemID != oldS {
		t.Fatalf("asked again: %s relying on %q, jobs %+v", gs.State, again.Stopped, again.Jobs)
	}
	if p := e.group().Primary; !p.Fenced || p.FencedByFlow != first.FlowID {
		t.Errorf("asked again, the primary is fenced by %q, want the first failover's", p.FencedByFlow)
	}
	if rec := e.transitionOf(again.FlowID); rec.approvedBy != "second" || rec.fenced != oldP || rec.instance != "i-0abc" ||
		!rec.loss || !rec.confirmed {
		t.Errorf("record = %+v", rec)
	}
	if story, want := e.story(seq), []string{EventFlowStarted + ":failover", EventStateChanged + ":switching"}; !slices.Equal(story, want) {
		t.Errorf("events = %v, want %v: no new fence", story, want)
	}

	// It fails again and is asked a third time, on the first fence still.
	fail(again.Jobs[0].JobID)
	e.reportAs(RoleStandby, isolatedAs("Primary"), false)
	e.reportAs(RoleStandby, isolatedAs("Primary"), false)
	_, third, err := e.flows.Failover(e.ctx, e.gs.Name, "cli", testApproval, testFence)
	if err != nil {
		t.Fatal(err)
	}
	e.promoteOK(RoleStandby, third.Jobs[0].JobID)
	if f := e.latest(); f.Status != FlowCompleted {
		t.Fatalf("flow = %s %q", f.Status, f.Message)
	}
	if gs := e.group(); gs.Primary.SystemID != oldS || !gs.Standby.Fenced || gs.Standby.FencedByFlow != first.FlowID {
		t.Errorf("after: primary %s, standby fenced=%v by %q", gs.Primary.SystemID, gs.Standby.Fenced, gs.Standby.FencedByFlow)
	}
}

// A primary that reported after it was recorded stopped was not stopped:
// however long ago, the failover is not asked again on that record.
func TestAFailoverIsNotAskedAgainAfterThePrimaryReported(t *testing.T) {
	e := newFlowEnv(t)
	e.protect()
	e.losePrimary()
	_, first, err := e.flows.Failover(e.ctx, e.gs.Name, "cli", testApproval, testFence)
	if err != nil {
		t.Fatal(err)
	}
	e.runJob(RoleStandby, first.Jobs[0].JobID, job.OutcomeFailed, model.ReplicationJobResult{})
	e.advance()
	e.reportAs(RoleStandby, isolatedAs("Secondary"), false)
	e.reportAs(RoleStandby, isolatedAs("Secondary"), false)
	if _, err := e.store.pool.Exec(e.ctx, `
UPDATE ha_flows SET started_at = started_at - interval '10 minutes' WHERE flow_id = $1`, first.FlowID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.pool.Exec(e.ctx, `
UPDATE ha_nodes SET last_contact_at = (SELECT started_at FROM ha_flows WHERE flow_id = $2) + interval '1 second'
 WHERE system_id = $1`, e.gs.Primary.SystemID, first.FlowID); err != nil {
		t.Fatal(err)
	}
	_, _, err = e.flows.Failover(e.ctx, e.gs.Name, "cli", testApproval, testFence)
	if !errors.Is(err, ErrNodeNotStopped) || !strings.Contains(err.Error(), "after failover "+first.FlowID+" recorded it as stopped") {
		t.Fatalf("err = %v", err)
	}
}

// A resume beside a standby the primary sees connected and Secondary: the
// primary is promoted again where it is, and the roles stay.
func TestResumeStartsThePrimaryAgain(t *testing.T) {
	e := newFlowEnv(t)
	e.protect()
	p := e.gs.Primary.SystemID
	// The primary rebooted: Secondary, its service down, still connected.
	e.reportAs(RolePrimary, steppedDown(), false)
	e.setState(StateDegraded)
	seq := e.eventSeq()

	gs, flow, err := e.flows.Resume(e.ctx, e.gs.Name, "cli", testApproval, ResumeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if gs.State != StateSwitching || flow.Kind != FlowResume || flow.Stopped != "" || flow.Jobs[0].SystemID != p {
		t.Fatalf("started %s relying on %q stopped, jobs %+v, group %s", flow.Kind, flow.Stopped, flow.Jobs, gs.State)
	}
	if spec := e.promoteSpecOf(flow.Jobs[0].JobID); spec.Peer != model.HAPeerConnected || spec.Step != 1 {
		t.Errorf("promotion = %+v", spec)
	}
	if rec := e.transitionOf(flow.FlowID); rec.from != p || rec.to != p || rec.fenced != "" || rec.loss || rec.confirmed {
		t.Errorf("record = %+v", rec)
	}
	if story, want := e.story(seq), []string{EventFlowStarted + ":resume", EventStateChanged + ":switching"}; !slices.Equal(story, want) {
		t.Errorf("events = %v, want %v", story, want)
	}

	e.runJob(RolePrimary, flow.Jobs[0].JobID, job.OutcomeCompleted, model.ReplicationJobResult{Role: "Primary", Disk: "UpToDate"})
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	e.advance()
	f := e.latest()
	if f.Status != FlowCompleted || !strings.Contains(f.Message, p+" (10.0.1.10) serves again") {
		t.Fatalf("flow = %s %q", f.Status, f.Message)
	}
	if gs := e.group(); gs.State != StateDegraded || gs.Primary.SystemID != p {
		t.Fatalf("after: %s, primary %s", gs.State, gs.Primary.SystemID)
	}
	e.reportAs(RoleStandby, inSyncAs("Secondary"), false)
	if s := e.state(); s != StateProtected {
		t.Errorf("the group is %s once both report in sync, want protected", s)
	}
}

// A resume beside a standby recorded as stopped fences it as it starts, and
// stops if that standby reports at all.
func TestResumeBesideAStoppedStandby(t *testing.T) {
	start := func(t *testing.T) (*flowEnv, Flow) {
		e := newFlowEnv(t)
		e.protect()
		// Both went down; the primary came back alone.
		e.silence(RoleStandby, 5*time.Minute)
		e.reportAs(RolePrimary, isolatedAs("Secondary"), false)
		e.setState(StateFailoverPending)
		_, flow, err := e.flows.Resume(e.ctx, e.gs.Name, "cli", testApproval,
			ResumeOptions{StandbyStopped: &StopRecord{Instance: "i-0def", Method: FenceTerminate}})
		if err != nil {
			t.Fatal(err)
		}
		return e, flow
	}

	t.Run("it fences the standby and promotes the primary", func(t *testing.T) {
		e, flow := start(t)
		s := e.gs.Standby.SystemID
		if flow.Stopped != s {
			t.Errorf("relies on %q stopped, want the standby", flow.Stopped)
		}
		if spec := e.promoteSpecOf(flow.Jobs[0].JobID); spec.Peer != model.HAPeerStopped {
			t.Errorf("promotion = %+v", spec)
		}
		if n := e.group().Standby; !n.Fenced || n.FencedByFlow != flow.FlowID {
			t.Errorf("standby fenced=%v by %q", n.Fenced, n.FencedByFlow)
		}
		if rec := e.transitionOf(flow.FlowID); rec.fenced != s || rec.instance != "i-0def" || rec.method != "terminate" ||
			!rec.confirmed || rec.loss || rec.from != rec.to {
			t.Errorf("record = %+v", rec)
		}
		e.promoteOK(RolePrimary, flow.Jobs[0].JobID)
		if f := e.latest(); f.Status != FlowCompleted {
			t.Fatalf("flow = %s %q", f.Status, f.Message)
		}
		if gs := e.group(); gs.State != StateDegraded || !gs.Standby.Fenced {
			t.Errorf("after: %s, standby fenced=%v", gs.State, gs.Standby.Fenced)
		}
	})
	t.Run("the stopped standby reporting stops it", func(t *testing.T) {
		e, flow := start(t)
		e.contactUnassigned(RoleStandby)
		f := e.latest()
		if f.Status != FlowFailed || !strings.Contains(f.Message, "recorded as stopped, reported to the framework") {
			t.Fatalf("flow = %s %q", f.Status, f.Message)
		}
		if s := e.jobStatus(flow.Jobs[0].JobID); s != job.StatusFailed {
			t.Errorf("the promotion that had not started is %s", s)
		}
	})
}

func TestResumeStartRefusals(t *testing.T) {
	stopped := &StopRecord{Instance: "i-0def", Method: FenceStop}
	primaryReplication := func(field, value string) func(*flowEnv) {
		return func(e *flowEnv) {
			e.editReport(RolePrimary, `jsonb_set(report, '{replication,`+field+`}', '"`+value+`"')`)
		}
	}
	for _, tc := range []struct {
		name    string
		prepare func(*flowEnv)
		appr    model.HAApproval
		opts    ResumeOptions
		want    error
		text    string
	}{
		{name: "no approver", appr: model.HAApproval{Reason: "x"}, want: ErrInvalidRequest, text: "who approved"},
		{name: "no stop method", opts: ResumeOptions{StandbyStopped: &StopRecord{Instance: "i-0def"}},
			want: ErrInvalidRequest, text: "--stop-method"},
		// The standby's own fresh Secondary report does not do: it may have
		// been promoted by hand since.
		{name: "not connected, no stop record", want: ErrWrongState, text: "--standby-stopped-instance",
			prepare: func(e *flowEnv) {
				if _, err := e.store.pool.Exec(e.ctx, `UPDATE ha_nodes SET report_received_at = now(), last_contact_at = now()
 WHERE system_id = $1`, e.gs.Standby.SystemID); err != nil {
					e.t.Fatal(err)
				}
			}},
		{name: "a stop record, the standby's contact fresh", opts: ResumeOptions{StandbyStopped: stopped},
			want: ErrNodeNotStopped, text: "the standby (sys-s-",
			prepare: func(e *flowEnv) { e.contactUnassigned(RoleStandby) }},
		{name: "a stop record, the primary sees the link up", opts: ResumeOptions{StandbyStopped: stopped},
			want: ErrNodeNotStopped, text: "reports the link to the standby connected",
			prepare: primaryReplication("connection", "Connected")},
		{name: "the primary Outdated", opts: ResumeOptions{StandbyStopped: stopped}, want: ErrWrongState,
			text: "reports its disk Outdated", prepare: primaryReplication("disk", "Outdated")},
		{name: "the primary sees its peer Primary", opts: ResumeOptions{StandbyStopped: stopped}, want: ErrWrongState,
			text: "reports its peer Primary", prepare: primaryReplication("peerRole", "Primary")},
		{name: "the primary fenced", opts: ResumeOptions{StandbyStopped: stopped}, want: ErrWrongState, text: "is fenced",
			prepare: func(e *flowEnv) {
				if _, err := e.store.pool.Exec(e.ctx, `
UPDATE ha_nodes SET fenced = true, fenced_by_flow = 'earlier' WHERE system_id = $1`, e.gs.Primary.SystemID); err != nil {
					e.t.Fatal(err)
				}
			}},
		{name: "the primary silent", opts: ResumeOptions{StandbyStopped: stopped}, want: ErrNodeSilent,
			text: "the primary (sys-p-", prepare: func(e *flowEnv) { e.silence(RolePrimary, 5*time.Minute) }},
		{name: "the primary cannot promote", opts: ResumeOptions{StandbyStopped: stopped}, want: ErrAgentOutdated,
			text: "does not run ha-promote jobs", prepare: func(e *flowEnv) {
				e.editReport(RolePrimary, `jsonb_set(report, '{jobKinds}', '["replication-setup"]')`)
			}},
		{name: "protected", opts: ResumeOptions{StandbyStopped: stopped}, want: ErrWrongState,
			text: "resume starts from failover_pending, degraded", prepare: func(e *flowEnv) { e.setState(StateProtected) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFlowEnv(t)
			e.protect()
			e.silence(RoleStandby, 5*time.Minute)
			e.reportAs(RolePrimary, isolatedAs("Secondary"), false)
			e.setState(StateDegraded)
			if tc.prepare != nil {
				tc.prepare(e)
			}
			appr := tc.appr
			if appr == (model.HAApproval{}) {
				appr = testApproval
			}
			_, _, err := e.flows.Resume(e.ctx, e.gs.Name, "cli", appr, tc.opts)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("err = %v, want %v about %q", err, tc.want, tc.text)
			}
			var flows int
			if err := e.store.pool.QueryRow(e.ctx, `SELECT count(*) FROM ha_flows WHERE group_id = $1`,
				e.gs.GroupID).Scan(&flows); err != nil {
				t.Fatal(err)
			}
			if s := e.group().Standby; flows != 0 || s.Fenced {
				t.Errorf("a refused resume left %d flow(s), the standby fenced=%v", flows, s.Fenced)
			}
		})
	}
}

// The last sync observed is when the earlier of the two reports that showed
// the pair in sync arrived, and nothing before both have.
func TestLastSyncObservedFollowsTheReports(t *testing.T) {
	e := newFlowEnv(t)
	e.setState(StateSyncing)
	e.reportAs(RoleStandby, inSyncAs("Secondary"), false)
	if gs := e.group(); gs.LastSyncConfirmedAt != nil {
		t.Fatalf("observed %s on one report", gs.LastSyncConfirmedAt)
	}
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	gs := e.group()
	if gs.LastSyncConfirmedAt == nil || !gs.LastSyncConfirmedAt.Equal(*gs.Standby.ReceivedAt) {
		t.Fatalf("observed %v, want the standby's report at %s", gs.LastSyncConfirmedAt, gs.Standby.ReceivedAt)
	}
	standbyAt := *gs.Standby.ReceivedAt
	e.reportAs(RolePrimary, inSyncAs("Primary"), true)
	if gs := e.group(); gs.LastSyncConfirmedAt == nil || !gs.LastSyncConfirmedAt.Equal(standbyAt) {
		t.Fatalf("observed %v after the primary's next report, want still %s", gs.LastSyncConfirmedAt, standbyAt)
	}
	e.reportAs(RoleStandby, inSyncAs("Secondary"), false)
	gs = e.group()
	if gs.LastSyncConfirmedAt == nil || !gs.LastSyncConfirmedAt.Equal(*gs.Primary.ReceivedAt) {
		t.Fatalf("observed %v, want the primary's report at %s", gs.LastSyncConfirmedAt, gs.Primary.ReceivedAt)
	}
	primaryAt := *gs.Primary.ReceivedAt
	e.reportAs(RoleStandby, isolatedAs("Secondary"), false)
	if gs := e.group(); gs.LastSyncConfirmedAt == nil || !gs.LastSyncConfirmedAt.Equal(primaryAt) {
		t.Fatalf("observed %v once the link is down, want it kept at %s", gs.LastSyncConfirmedAt, primaryAt)
	}
}
